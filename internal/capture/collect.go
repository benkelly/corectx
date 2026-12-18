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
	Threads     *int                `json:"threads,omitempty"`
	RSSKB       *int64              `json:"rss_kb,omitempty"`
	Files       *int                `json:"files,omitempty"`
	Names       *analyse.ProcNames  `json:"names,omitempty"`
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
	m.Errors = append(m.Errors, readCounts(procRoot, pid, &m)...)
	readNames(proc, &m)
	if err := copyFile(filepath.Join(proc, "exe"), filepath.Join(tmp, "binary")); err != nil {
		m.Errors = append(m.Errors, "binary: "+err.Error())
	}
	var errs []string
	m.Mapped, m.ExecMemory, errs = copyMapped(proc, filepath.Join(tmp, "root"))
	m.Errors = append(m.Errors, errs...)
	if err := writeFile(filepath.Join(tmp, "core"), core); err != nil {
		return err
	}
	if err := writeMeta(tmp, &m); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

// maxStatus is the most bytes of /proc/<pid>/status that the helper reads.
const maxStatus = 64 << 10

// CollectNames is true when baselines.names is on. Tests set it. The helper reads
// cmdline and environ only then.
var CollectNames bool

// ReadProcText reads one cmdline or environ file, at most limit bytes. Tests replace
// it, and fail if it is called while names are off.
var ReadProcText = readProcTextFile

func readProcTextFile(path string, limit int) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return analyse.ReadProcText(f, limit)
}

// readNames reads cmdline and environ before the core, only when names are on. A failed
// read leaves that list out, names the reason, and never stops the capture.
func readNames(proc string, m *Meta) {
	if !CollectNames {
		return
	}
	n := &analyse.ProcNames{}
	got := false
	var cuts []string
	cmd, cmdCut, err := ReadProcText(filepath.Join(proc, "cmdline"), analyse.MaxProcText)
	if err != nil {
		m.Errors = append(m.Errors, "cmdline: "+err.Error())
	} else {
		got = true
		args, pos, other := analyse.ArgNames(analyse.SplitNUL(cmd))
		args, more := capNames(args)
		n.Args, n.ArgsOther, n.ArgsMore, n.Positional = args, other, more, pos
		if cmdCut {
			cuts = append(cuts, "cmdline")
		}
	}
	env, envCut, err := ReadProcText(filepath.Join(proc, "environ"), analyse.MaxProcText)
	if err != nil {
		m.Errors = append(m.Errors, "environ: "+err.Error())
	} else {
		got = true
		names, other := analyse.EnvNames(analyse.SplitNUL(env))
		names, more := capNames(names)
		n.Env, n.EnvOther, n.EnvMore = names, other, more
		if envCut {
			cuts = append(cuts, "environ")
		}
	}
	if !got {
		return
	}
	if len(cuts) > 0 {
		n.Cut = strings.Join(cuts, " and ") + fmt.Sprintf(" cut at %d KiB", analyse.MaxProcText>>10)
	}
	m.Names = n
}

func capNames(names []string) ([]string, int) {
	if names == nil {
		names = []string{}
	}
	if len(names) <= analyse.MaxNames {
		return names, 0
	}
	return names[:analyse.MaxNames], len(names) - analyse.MaxNames
}

// readCounts sets the thread count and the resident memory from /proc/<pid>/status, and
// the count of names in /proc/<pid>/fd. Both are views of the kernel, not files of the
// target. It returns the reason for each value that it could not read.
func readCounts(procRoot string, pid int, m *Meta) (errs []string) {
	proc := filepath.Join(procRoot, strconv.Itoa(pid))
	if f, err := os.Open(filepath.Join(proc, "status")); err != nil {
		errs = append(errs, "status: "+err.Error())
	} else {
		b, err := io.ReadAll(io.LimitReader(f, maxStatus))
		f.Close()
		if err != nil {
			errs = append(errs, "status: "+err.Error())
		}
		for line := range strings.Lines(string(b)) {
			k, v, _ := strings.Cut(line, ":")
			v = strings.TrimSuffix(strings.TrimSpace(v), " kB")
			switch k {
			case "Threads":
				if n, err := strconv.Atoi(v); err == nil {
					m.Threads = &n
				}
			case "VmRSS":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					m.RSSKB = &n
				}
			}
		}
		if m.Threads == nil || m.RSSKB == nil {
			errs = append(errs, fmt.Sprintf("status: no Threads or no VmRSS line in the first %d KiB", maxStatus>>10))
		}
	}
	n, capped, err := analyse.CountFDs(os.DirFS(procRoot), strconv.Itoa(pid)+"/fd")
	switch {
	case err != nil:
		errs = append(errs, "fd: "+err.Error())
	case capped:
		errs = append(errs, fmt.Sprintf("fd: the count stopped at %d open files", n))
		fallthrough
	default:
		m.Files = &n
	}
	return errs
}

const (
	maxMappedFile  = 512 << 20
	maxMappedTotal = 1 << 30
)

// copyMapped copies the shared libraries that the process mapped, so that gdb can use
// the container's own files as its sysroot. The executable is already in "binary".
// Only executable mappings count, so a large mapped data file is never copied. It returns
// the list for meta.json, with no memfd, and the count of executable memory.
func copyMapped(proc, root string) (mapped []analyse.Mapped, mem *analyse.ExecMemory, errs []string) {
	maps, err := os.ReadFile(filepath.Join(proc, "maps"))
	if err != nil {
		return nil, nil, []string{err.Error()}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil, []string{err.Error()}
	}
	dst, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, []string{err.Error()}
	}
	defer dst.Close()
	files, count := analyse.ExecMaps(string(maps))
	exe, _ := os.Readlink(filepath.Join(proc, "exe"))
	exe = strings.TrimSuffix(exe, " (deleted)")
	var total int64
	more := 0
	for _, e := range files {
		if e.Memfd {
			continue
		}
		none := ""
		if e.Path != exe {
			if rel, err := analyse.CopyPath(e.Path); err != nil {
				errs = append(errs, fmt.Sprintf("skipped %q: %v", analyse.Clip(e.Path), err))
				none = "not copied: " + err.Error()
			} else {
				none, errs = copyOne(proc, dst, rel, e, &total, errs)
			}
		}
		if len(mapped) == analyse.MaxMapped {
			more++
			continue
		}
		m := analyse.Mapped{Path: analyse.Clip(e.Path), Exe: e.Path == exe, None: none}
		if m.Path != e.Path && !m.Exe && m.None == "" {
			// The agent finds the copy by the path in meta.json, so only an unchanged path works.
			m.None = "no build ID: the path has control characters, or is over 300 characters"
		}
		mapped = append(mapped, m)
	}
	if more > 0 {
		errs = append(errs, fmt.Sprintf("mapped: %d more files over the limit of %d are not listed", more, analyse.MaxMapped))
	}
	return mapped, &count, errs
}

// copyOne copies one mapped file to rel in root, and returns why it did not, or "".
func copyOne(proc string, root *os.Root, rel string, e analyse.MapsEntry, total *int64, errs []string) (string, []string) {
	// map_files opens the mapped file itself. A path under /proc/<pid>/root could
	// follow a symlink in the container to a file on the host.
	src := filepath.Join(proc, "map_files", e.Range)
	// Only regular files: a mapped device such as /dev/zero never ends.
	st, err := os.Stat(src)
	if err != nil {
		return "not copied", errs
	}
	if !st.Mode().IsRegular() {
		return "not a regular file", errs
	}
	if st.Size() > maxMappedFile || *total+st.Size() > maxMappedTotal {
		return "not copied: over the copy limit", append(errs, fmt.Sprintf("skipped %q: %d bytes is over the copy limit", analyse.Clip(e.Path), st.Size()))
	}
	*total += st.Size()
	if err := copyInto(root, rel, src); err != nil {
		return "not copied", append(errs, err.Error())
	}
	return "", errs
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
