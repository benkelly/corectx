package live

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// mapOf returns the mapping of a file in root, with the device and inode of the file.
func mapOf(t *testing.T, root, path string) Mapping {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(root, path), &st); err != nil {
		t.Fatal(err)
	}
	return Mapping{Major: unix.Major(st.Dev), Minor: unix.Minor(st.Dev), Inode: st.Ino, Path: path}
}

// TestCopyMappedFileChecksInode builds a container root with one file for each case.
func TestCopyMappedFileChecksInode(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	write := func(path, content string) {
		os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755)
		os.WriteFile(filepath.Join(root, path), []byte(content), 0o644)
	}
	write("/usr/lib/good.so", "good")
	write("/usr/lib/replaced.so", "new file at the old path")
	write("/real/target.so", "behind a symlink")
	os.MkdirAll(filepath.Join(root, "lib"), 0o755)
	// Absolute symlinks: inside the root, they must resolve inside the root, not on the host.
	os.Symlink("/real/target.so", filepath.Join(root, "lib/link.so"))
	os.Symlink("/../../../../etc/hostname", filepath.Join(root, "lib/escape.so"))
	if err := syscall.Mkfifo(filepath.Join(root, "usr/lib/fifo.so"), 0o644); err != nil {
		t.Fatal(err)
	}

	replaced := mapOf(t, root, "/usr/lib/replaced.so")
	replaced.Inode++ // the process maps another file than the one at this path now
	link := mapOf(t, root, "/real/target.so")
	link.Path = "/lib/link.so"
	maps := []Mapping{
		mapOf(t, root, "/usr/lib/good.so"),
		replaced,
		mapOf(t, root, "/usr/lib/fifo.so"),
		{Major: 1, Minor: 2, Inode: 3, Path: "/usr/lib/gone.so", Deleted: true},
		link,
		{Major: 1, Minor: 2, Inode: 4, Path: "/lib/escape.so"},
	}
	copied, skipped, err := CopyMapped(root, maps, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(copied, []string{"/usr/lib/good.so", "/lib/link.so"}) {
		t.Errorf("copied %v, want good.so and link.so", copied)
	}
	for path, content := range map[string]string{"usr/lib/good.so": "good", "lib/link.so": "behind a symlink"} {
		if b, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(b) != content {
			t.Errorf("%s: %q, %v; want %q", path, b, err, content)
		}
	}
	want := map[string]string{"/usr/lib/replaced.so": "inode", "/usr/lib/fifo.so": "not a regular file",
		"/usr/lib/gone.so": "deleted", "/lib/escape.so": "open"}
	for _, s := range skipped {
		if w, ok := want[s.Path]; !ok || !strings.Contains(s.Reason, w) {
			t.Errorf("skipped %s: %q; want a reason with %q", s.Path, s.Reason, w)
		}
		delete(want, s.Path)
	}
	for path := range want {
		t.Errorf("%s was not skipped", path)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/hostname")); err == nil {
		t.Error("the copy followed a symlink out of the root")
	}
}

// TestCopyMappedStaysInDir: a path in maps is text from the target. With "..", the copy
// must still land inside dir.
func TestCopyMappedStaysInDir(t *testing.T) {
	root, parent := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "a", "b")
	os.WriteFile(filepath.Join(root, "escape2.so"), []byte("x"), 0o644)
	m := mapOf(t, root, "/escape2.so")
	m.Path = "/../../escape2.so"
	copied, _, err := CopyMapped(root, []Mapping{m}, dir)
	if err != nil || len(copied) != 1 {
		t.Fatalf("copied %v, %v", copied, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape2.so")); err != nil {
		t.Errorf("want the copy inside dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape2.so")); err == nil {
		t.Error("the copy left dir")
	}
}
