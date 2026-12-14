package analyse

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

// Owner is the workload that owns a pod: its controller, and for a ReplicaSet, the
// controller of the ReplicaSet. A pod with no controller is its own owner.
type Owner struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Mapped is one executable mapping of a file, and its build ID or the reason for none.
type Mapped struct {
	Path string `json:"path"`
	Exe  bool   `json:"exe,omitempty"`
	ID   string `json:"id,omitempty"`
	None string `json:"none,omitempty"`
}

// ExecMemory counts the executable mappings with no file, of a deleted file, and of a memfd.
type ExecMemory struct {
	NoFile  int `json:"no_file"`
	Deleted int `json:"deleted"`
	Memfd   int `json:"memfd"`
}

// MapsEntry is one executable mapping of a file in /proc/<pid>/maps. Path is text from
// the target, with no " (deleted)" suffix.
type MapsEntry struct {
	Range string
	Path  string
	Memfd bool
}

// MaxMapped is the most mapped files that a result lists, the limit of CopyMapped.
const MaxMapped = 512

// MappedHashTotal bounds the hashes of all mapped files of one result together. The
// helper copies at most 1 GiB of mapped files (maxMappedTotal). SHA-256 reads at least
// 100 MiB each second, so 1 GiB takes about 10 s, and 30 s leaves a margin.
var MappedHashTotal = HashLimits{Size: 1 << 30, Time: 30 * time.Second}

// ExecMaps reads the executable mappings of /proc/<pid>/maps. files has each path once,
// in the order of maps. A memfd counts as memfd only, also when it is deleted.
// [vdso] and [vsyscall] come from the kernel, so they do not count.
func ExecMaps(maps string) (files []MapsEntry, mem ExecMemory) {
	seen := map[string]bool{}
	for line := range strings.Lines(maps) {
		line = strings.TrimSuffix(line, "\n")
		f := strings.Fields(line)
		if len(f) < 5 || !strings.Contains(f[1], "x") {
			continue
		}
		path, deleted := strings.CutSuffix(mapsPath(line), " (deleted)")
		memfd := strings.HasPrefix(path, "/memfd:")
		switch {
		case path == "[vdso]" || path == "[vsyscall]":
			continue
		case memfd:
			mem.Memfd++
		case !strings.HasPrefix(path, "/"):
			mem.NoFile++
			continue
		case deleted:
			mem.Deleted++
		}
		if !seen[path] {
			seen[path] = true
			files = append(files, MapsEntry{Range: f[0], Path: path, Memfd: memfd})
		}
	}
	return files, mem
}

// mapsPath returns the path of a maps line: the rest of the line after five fields. A
// path can hold spaces.
func mapsPath(line string) string {
	rest := line
	for range 5 {
		rest = strings.TrimLeft(rest, " ")
		i := strings.IndexByte(rest, ' ')
		if i < 0 {
			return ""
		}
		rest = rest[i:]
	}
	return strings.TrimLeft(rest, " ")
}

// ReadBuildIDs reads the build ID of each file in root, as ReadBuild does, but with no Go
// build information. rels come from CopyPath. Each file keeps the limits of each, and the
// hashes of all files together stay within total. An empty path gets an empty Build.
func ReadBuildIDs(ctx context.Context, root *os.Root, rels []string, each, total HashLimits) []Build {
	ctx, cancel := context.WithTimeoutCause(ctx, total.Time,
		fmt.Errorf("hash over the total limit of %s for all mapped files", total.Time))
	defer cancel()
	left := total.Size
	out := make([]Build, len(rels))
	for i, p := range rels {
		if p == "" {
			continue
		}
		f, st, err := openRegularIn(root, p)
		if err != nil {
			out[i].None = Clip(err.Error())
			continue
		}
		size := st.Size()
		switch out[i].ID = noteID(f, size); {
		case out[i].ID != "":
		case size <= each.Size && size > left:
			out[i].None = fmt.Sprintf("over the total hash limit of %d MiB for all mapped files", total.Size>>20)
		default:
			if size <= each.Size {
				left -= size
			}
			out[i].ID, out[i].None = hashFile(ctx, f, size, each)
		}
		f.Close()
	}
	return out
}

// openRegularIn opens the regular file rel in root, as openRegular does. It never follows
// a link, and never waits on a FIFO.
func openRegularIn(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	if st, err := root.Lstat(rel); err != nil {
		return nil, nil, err
	} else if !st.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}
