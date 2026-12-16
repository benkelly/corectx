package live

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	return Mapping{Major: unix.Major(st.Dev), Minor: unix.Minor(st.Dev), Inode: st.Ino, Path: path, Exec: true}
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
		{Major: 1, Minor: 2, Inode: 4, Path: "/lib/escape.so", Exec: true},
	}
	copied, skipped, err := CopyMapped(root, maps, dir, DefaultLimits)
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

// TestCopyMappedStaysInDir: a path in maps is text from the target. A path with ".." is
// skipped with a reason, and no file is written.
func TestCopyMappedStaysInDir(t *testing.T) {
	root, parent := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "a", "b")
	os.WriteFile(filepath.Join(root, "escape2.so"), []byte("x"), 0o644)
	m := mapOf(t, root, "/escape2.so")
	m.Path = "/../../escape2.so"
	copied, skipped, err := CopyMapped(root, []Mapping{m}, dir, DefaultLimits)
	if err != nil || len(copied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, `".." part`) {
		t.Fatalf("copied %v, skipped %v, %v; want a skip with the reason", copied, skipped, err)
	}
	filepath.WalkDir(parent, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("a file was written: %s", p)
		}
		return nil
	})
}

// TestCopyMappedSkipsData: a debugger needs the files with code. A mapped database, cache,
// or key file stays out of the snapshot.
func TestCopyMappedSkipsData(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(root, "var/lib/db"), 0o755)
	os.WriteFile(filepath.Join(root, "var/lib/db/customers.dat"), []byte("secret rows"), 0o644)
	m := mapOf(t, root, "/var/lib/db/customers.dat")
	m.Exec = false
	copied, skipped, err := CopyMapped(root, []Mapping{m}, dir, DefaultLimits)
	if err != nil || len(copied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "no executable mapping") {
		t.Errorf("copied %v, skipped %+v, %v; want the data file skipped", copied, skipped, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "var/lib/db/customers.dat")); err == nil {
		t.Error("the data file was copied")
	}
}

func TestCopyMappedLimits(t *testing.T) {
	root := t.TempDir()
	for name, size := range map[string]int{"a.so": 6, "b.so": 6, "c.so": 6, "big.so": 100} {
		os.WriteFile(filepath.Join(root, name), make([]byte, size), 0o644)
	}
	maps := func(names ...string) []Mapping {
		var ms []Mapping
		for _, n := range names {
			ms = append(ms, mapOf(t, root, "/"+n))
		}
		return ms
	}
	for _, tt := range []struct {
		name   string
		limits Limits
		maps   []Mapping
		copied []string
		skip   string
	}{
		{"one file", Limits{File: 10, Total: 1000, Files: 10}, maps("a.so", "big.so"), []string{"/a.so"}, "100 bytes, over the limit of 10"},
		{"total", Limits{File: 10, Total: 10, Files: 10}, maps("a.so", "b.so"), []string{"/a.so"}, "over the total limit of 10"},
		{"files", Limits{File: 10, Total: 1000, Files: 2}, maps("a.so", "b.so", "c.so"), []string{"/a.so", "/b.so"}, "limit of 2 files"},
	} {
		dir := t.TempDir()
		copied, skipped, err := CopyMapped(root, tt.maps, dir, tt.limits)
		if err != nil || !slices.Equal(copied, tt.copied) || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, tt.skip) {
			t.Errorf("%s: copied %v, skipped %+v, %v; want %v and a reason with %q", tt.name, copied, skipped, err, tt.copied, tt.skip)
		}
	}
}

// TestCopyMappedFileGrows: the file grows after the size check. The limit holds during
// the copy too, and no partial copy stays.
func TestCopyMappedFileGrows(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "grow.so")
	os.WriteFile(path, make([]byte, 6), 0o644)
	beforeRead = func(string) {
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.Write(make([]byte, 100))
		f.Close()
	}
	defer func() { beforeRead = nil }()
	copied, skipped, err := CopyMapped(root, []Mapping{mapOf(t, root, "/grow.so")}, dir, Limits{File: 10, Total: 100, Files: 10})
	if err != nil || len(copied) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "grew over the limit of 10 bytes") {
		t.Errorf("copied %v, skipped %+v, %v; want the file skipped because it grew", copied, skipped, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "grow.so")); err == nil {
		t.Error("a partial copy stayed")
	}
}

// TestCopyMappedPaths: the copy skips a memfd, refuses a path with a ".." part, and never
// writes through a link in the copy folder.
func TestCopyMappedPaths(t *testing.T) {
	root, sandbox := t.TempDir(), t.TempDir()
	dir, outside := filepath.Join(sandbox, "copy"), filepath.Join(sandbox, "outside")
	os.MkdirAll(dir, 0o755)
	os.MkdirAll(outside, 0o755)
	os.Symlink(outside, filepath.Join(dir, "usr"))
	os.MkdirAll(filepath.Join(root, "lib"), 0o755)
	os.MkdirAll(filepath.Join(root, "usr"), 0o755)
	os.WriteFile(filepath.Join(root, "lib/a.so"), []byte("A"), 0o644)
	os.WriteFile(filepath.Join(root, "usr/b.so"), []byte("B"), 0o644)
	dots := mapOf(t, root, "/lib/a.so")
	dots.Path = "/lib/../lib/a.so"
	memfd := mapOf(t, root, "/lib/a.so")
	memfd.Path = "/memfd:jit"
	_, skipped, err := CopyMapped(root, []Mapping{dots, memfd, mapOf(t, root, "/usr/b.so")}, dir, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"/lib/../lib/a.so": `".." part`, "/memfd:jit": "memfd", "/usr/b.so": ""}
	for _, s := range skipped {
		if w, ok := want[s.Path]; !ok || !strings.Contains(s.Reason, w) {
			t.Errorf("skipped %s: %q; want a reason with %q", s.Path, s.Reason, w)
		}
		delete(want, s.Path)
	}
	for path := range want {
		t.Errorf("%s was not skipped", path)
	}
	if es, _ := os.ReadDir(outside); len(es) != 0 {
		t.Errorf("the copy wrote through a link: %v", es)
	}
}

// TestCopyExeOnly: CopyExe copies the executable of a process, and no other mapped file.
func TestCopyExeOnly(t *testing.T) {
	dir := t.TempDir()
	exe, _, _, err := copyExeOf("/proc", os.Getpid(), dir)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Readlink("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	if exe != "/proc/"+strconv.Itoa(os.Getpid())+"/exe" {
		t.Errorf("exe %q, want the /proc path for the debugger", exe)
	}
	var files []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, strings.TrimPrefix(p, dir))
		}
		return nil
	})
	if !slices.Equal(files, []string{self}) {
		t.Errorf("copied %v, want only the executable %s", files, self)
	}
}
