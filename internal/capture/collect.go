// Package capture saves core files on a node and uploads them to object storage.
package capture

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

// Meta describes one captured crash. It is stored next to the core as meta.json.
type Meta struct {
	ID          string              `json:"id"`
	Time        time.Time           `json:"time"`
	PID         int                 `json:"pid"`
	Signal      int                 `json:"signal"`
	ContainerID string              `json:"container_id,omitempty"`
	Node        string              `json:"node,omitempty"`
	Namespace   string              `json:"namespace,omitempty"`
	Pod         string              `json:"pod,omitempty"`
	Container   string              `json:"container,omitempty"`
	Image       string              `json:"image,omitempty"`
	ImageID     string              `json:"image_id,omitempty"`
	Owner       *analyse.Owner      `json:"owner,omitempty"`
	Build       *analyse.Build      `json:"build,omitempty"`
	Mapped      []analyse.Mapped    `json:"mapped,omitempty"`
	ExecMemory  *analyse.ExecMemory `json:"exec_memory,omitempty"`
	Errors      []string            `json:"errors,omitempty"`
}

var containerIDRe = regexp.MustCompile(`[0-9a-f]{64}`)

// containerID returns the innermost container ID in a /proc/<pid>/cgroup file.
func containerID(cgroup string) string {
	ids := containerIDRe.FindAllString(cgroup, -1)
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}

// Collect runs as the kernel core_pattern helper, with the core on stdin.
// It only writes to local disk, so a slow network cannot hold the crashing process.
// The spool entry appears under its final name only when it is complete.
func Collect(base, procRoot string, pid, sig int, unix int64, core io.Reader) error {
	m := Meta{ID: fmt.Sprintf("%d-%d", unix, pid), Time: time.Unix(unix, 0).UTC(), PID: pid, Signal: sig}
	final := filepath.Join(base, "spool", m.ID)
	tmp := final + ".tmp"
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	// A failed write must not leave a partial core on the node. After the rename, tmp is gone.
	defer os.RemoveAll(tmp)
	proc := filepath.Join(procRoot, strconv.Itoa(pid))

	// Read /proc before the core: the process is gone after stdin is drained.
	if b, err := os.ReadFile(filepath.Join(proc, "cgroup")); err == nil {
		m.ContainerID = containerID(string(b))
	} else {
		m.Errors = append(m.Errors, err.Error())
	}
	if err := copyFile(filepath.Join(proc, "exe"), filepath.Join(tmp, "binary")); err != nil {
		m.Errors = append(m.Errors, "binary: "+err.Error())
	}
	m.Errors = append(m.Errors, copyMapped(proc, filepath.Join(tmp, "root"))...)
	if err := writeFile(filepath.Join(tmp, "core"), core); err != nil {
		return err
	}
	if err := writeMeta(tmp, &m); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

const (
	maxMappedFile  = 512 << 20
	maxMappedTotal = 1 << 30
)

// copyMapped copies the shared libraries that the process mapped, so that gdb can use
// the container's own files as its sysroot. The executable is already in "binary".
// Only executable mappings count, so a large mapped data file is never copied.
func copyMapped(proc, root string) (errs []string) {
	maps, err := os.ReadFile(filepath.Join(proc, "maps"))
	if err != nil {
		return []string{err.Error()}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return []string{err.Error()}
	}
	dst, err := os.OpenRoot(root)
	if err != nil {
		return []string{err.Error()}
	}
	defer dst.Close()
	exe, _ := os.Readlink(filepath.Join(proc, "exe"))
	seen := map[string]bool{strings.TrimSuffix(exe, " (deleted)"): true}
	var total int64
	for _, line := range strings.Split(string(maps), "\n") {
		f := strings.Fields(line)
		i := strings.Index(line, " /") // the path is the rest of the line, and can contain spaces
		if len(f) < 6 || !strings.Contains(f[1], "x") || i < 0 {
			continue
		}
		path := strings.TrimSuffix(strings.TrimSpace(line[i:]), " (deleted)")
		if seen[path] {
			continue
		}
		seen[path] = true
		if strings.HasPrefix(path, "/memfd:") {
			continue
		}
		rel, err := analyse.CopyPath(path)
		if err != nil {
			errs = append(errs, fmt.Sprintf("skipped %q: %v", analyse.Clip(path), err))
			continue
		}
		// map_files opens the mapped file itself. A path under /proc/<pid>/root could
		// follow a symlink in the container to a file on the host.
		src := filepath.Join(proc, "map_files", f[0])
		// Only regular files: a mapped device such as /dev/zero never ends.
		st, err := os.Stat(src)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if st.Size() > maxMappedFile || total+st.Size() > maxMappedTotal {
			errs = append(errs, fmt.Sprintf("skipped %q: %d bytes is over the copy limit", analyse.Clip(path), st.Size()))
			continue
		}
		total += st.Size()
		if err := copyInto(dst, rel, src); err != nil {
			errs = append(errs, err.Error())
		}
	}
	return errs
}

// copyInto copies the file src to rel in root, through CreateCopy.
func copyInto(root *os.Root, rel, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := analyse.CreateCopy(root, rel)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func copyFile(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFile(dst, f)
}

func writeFile(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func writeMeta(dir string, m *Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "meta.json"), append(b, '\n'), 0o600)
}

func readMeta(dir string) (*Meta, error) {
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var m Meta
	return &m, json.Unmarshal(b, &m)
}
