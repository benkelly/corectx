package live

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// CopyMapped copies each mapped file into dir, at its path in the container. root is
// /proc/<pid>/root. Each file opens with openat2 and RESOLVE_IN_ROOT, so an absolute
// symlink resolves inside the container, never on the node. A file must be regular, and
// its device and inode must equal the ones in /proc/<pid>/maps. Else the copy skips it:
// the path can hold another file than the one that the process maps.
func CopyMapped(root string, maps []Mapping, dir string, limits Limits) ([]string, []Skip, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", root, err)
	}
	defer unix.Close(rootFD)
	var copied []string
	var skipped []Skip
	for _, m := range maps {
		if m.Deleted {
			skipped = append(skipped, Skip{m.Path, "deleted: the file is gone from its path"})
			continue
		}
		if err := copyOne(rootFD, m, dir); err != nil {
			skipped = append(skipped, Skip{m.Path, err.Error()})
			continue
		}
		copied = append(copied, m.Path)
	}
	return copied, skipped, nil
}

func copyOne(rootFD int, m Mapping, dir string) error {
	// O_NONBLOCK, so that a FIFO at the path cannot block the open.
	fd, err := unix.Openat2(rootFD, m.Path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	src := os.NewFile(uintptr(fd), m.Path)
	defer src.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("not a regular file")
	}
	if unix.Major(st.Dev) != m.Major || unix.Minor(st.Dev) != m.Minor || st.Ino != m.Inode {
		return errors.New("device or inode differs from /proc/<pid>/maps: another file is at this path now")
	}
	// The path comes from the target, so Clean keeps the copy inside dir.
	dst := filepath.Join(dir, filepath.Clean("/"+m.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
