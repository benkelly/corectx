package live

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/benkelly/corectx/internal/analyse"
	"golang.org/x/sys/unix"
)

// CopyMapped copies each mapped file with code into dir, at its path in the container.
// root is /proc/<pid>/root. Each file opens with openat2, O_PATH, and RESOLVE_IN_ROOT, so
// an absolute symlink resolves inside the container, never on the node. A file must be
// regular, have an executable mapping, fit the limits, and have the device and inode of
// /proc/<pid>/maps. Only then does the copy open it for reading. Else it skips the file:
// the path can hold another file than the one that the process maps. The copy goes
// through analyse.CopyPath and analyse.CreateCopy, so it stays in dir.
func CopyMapped(root string, maps []Mapping, dir string, limits Limits) ([]string, []Skip, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", root, err)
	}
	defer unix.Close(rootFD)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	out, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer out.Close()
	var copied []string
	var skipped []Skip
	var total int64
	for _, m := range maps {
		reason := ""
		rel, err := analyse.CopyPath(m.Path)
		switch {
		case err != nil:
			reason = err.Error()
		case m.Deleted:
			reason = "deleted: the file is gone from its path"
		case !m.Exec:
			reason = "no executable mapping: a debugger needs only files with code"
		case len(copied) >= limits.Files:
			reason = fmt.Sprintf("over the limit of %d files", limits.Files)
		}
		if reason == "" {
			n, err := copyOne(rootFD, m, out, rel, limits, total)
			if err == nil {
				total += n
				copied = append(copied, m.Path)
				continue
			}
			reason = err.Error()
		}
		skipped = append(skipped, Skip{m.Path, reason})
	}
	return copied, skipped, nil
}

// beforeRead runs between the checks and the read. Tests use it to change the file.
var beforeRead func(path string)

func sameFile(st *unix.Stat_t, m Mapping) bool {
	return unix.Major(st.Dev) == m.Major && unix.Minor(st.Dev) == m.Minor && st.Ino == m.Inode
}

// copyOne copies one file, and returns its size. used is the size of the files before it.
// rel is the path in out from analyse.CopyPath.
func copyOne(rootFD int, m Mapping, out *os.Root, rel string, limits Limits, used int64) (int64, error) {
	// O_PATH opens nothing for reading, so a device node or a FIFO has no side effect.
	pfd, err := unix.Openat2(rootFD, m.Path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return 0, fmt.Errorf("open: %w", err)
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return 0, fmt.Errorf("stat: %w", err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return 0, errors.New("not a regular file")
	case !sameFile(&st, m):
		return 0, errors.New("device or inode differs from /proc/<pid>/maps: another file is at this path now")
	case st.Size > limits.File:
		return 0, fmt.Errorf("%d bytes, over the limit of %d bytes for one file", st.Size, limits.File)
	case used+st.Size > limits.Total:
		return 0, fmt.Errorf("%d bytes, over the total limit of %d bytes", st.Size, limits.Total)
	}
	if beforeRead != nil {
		beforeRead(m.Path)
	}
	// Open the checked file itself for reading, not the path again.
	fd, err := unix.Open(fmt.Sprintf("/proc/self/fd/%d", pfd), unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open for reading: %w", err)
	}
	src := os.NewFile(uintptr(fd), m.Path)
	defer src.Close()
	if err := unix.Fstat(fd, &st); err != nil || !sameFile(&st, m) {
		return 0, errors.New("the file changed between the check and the read")
	}
	dst, err := analyse.CreateCopy(out, rel)
	if err != nil {
		return 0, err
	}
	// A file can grow after the check, so the limit holds during the copy too.
	room := min(limits.File, limits.Total-used)
	n, err := io.Copy(dst, io.LimitReader(src, room+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > room {
		err = fmt.Errorf("grew over the limit of %d bytes while it was copied", room)
	}
	if err != nil {
		out.Remove(rel)
		return 0, err
	}
	return n, nil
}
