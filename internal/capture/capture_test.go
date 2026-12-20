package capture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/benkelly/corectx/internal/analyse"
)

const (
	podID  = "1111111111111111111111111111111111111111111111111111111111111111"
	nodeID = "2222222222222222222222222222222222222222222222222222222222222222"
)

func TestCollect(t *testing.T) {
	base, proc := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(proc, "42"), 0o755)
	os.WriteFile(filepath.Join(proc, "42", "cgroup"), []byte("0::/docker/"+nodeID+"/kubelet.slice/cri-containerd-"+podID+".scope\n"), 0o644)
	os.WriteFile(filepath.Join(proc, "42", "status"), []byte("VmRSS:\t4 kB\nThreads:\t1\n"), 0o644)
	os.MkdirAll(filepath.Join(proc, "42", "fd"), 0o755)
	app := filepath.Join(t.TempDir(), "app")
	os.WriteFile(app, []byte("ELF"), 0o755)
	os.Symlink(app, filepath.Join(proc, "42", "exe"))
	mf := filepath.Join(proc, "42", "map_files")
	os.MkdirAll(mf, 0o755)
	os.WriteFile(filepath.Join(mf, "a-b"), []byte("LIBC"), 0o644)
	os.WriteFile(filepath.Join(mf, "c-d"), []byte("ELF"), 0o644)
	if err := syscall.Mkfifo(filepath.Join(mf, "e-f"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(mf, "i-j"), []byte("OLD"), 0o644)
	os.WriteFile(filepath.Join(mf, "k-l"), []byte("DATA"), 0o644)
	os.WriteFile(filepath.Join(mf, "m-n"), nil, 0o644)
	os.Truncate(filepath.Join(mf, "m-n"), maxMappedFile+1) // sparse: no real disk use
	os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(
		"a-b r-xp 00000000 00:1f 123                        /lib/libc.so.6\n"+
			"c-d r-xp 00000000 00:1f 124 "+app+"\n"+
			"e-f r-xs 00000000 00:05 4 /dev/fifo\n"+
			"g-h rw-p 00000000 00:00 0 [heap]\n"+
			"i-j r-xp 00000000 00:1f 125 /usr/lib/my lib.so (deleted)\n"+
			"k-l r--p 00000000 00:1f 126 /data/big.db\n"+
			"m-n r-xp 00000000 00:1f 127 /lib/huge.so\n"), 0o644)

	if err := Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "spool", "1796648520-42")
	m, err := readMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.ContainerID != podID || m.Signal != 11 || m.PID != 42 ||
		len(m.Errors) != 1 || !strings.HasPrefix(m.Errors[0], `skipped "/lib/huge.so"`) {
		t.Errorf("meta = %+v", m)
	}
	for name, want := range map[string]string{
		"core": "CORE", "binary": "ELF", "root/lib/libc.so.6": "LIBC", "root/usr/lib/my lib.so": "OLD"} {
		if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s = %q, want %q", name, b, want)
		}
	}
	for _, skipped := range []string{"root" + app, "root/dev", "root/data", "root/lib/huge.so"} {
		if _, err := os.Stat(filepath.Join(dir, skipped)); !os.IsNotExist(err) {
			t.Errorf("%s was copied", skipped)
		}
	}
	if _, err := os.Stat(dir + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("tmp dir still exists")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestCollectRemovesPartialDir(t *testing.T) {
	base, proc := t.TempDir(), t.TempDir()
	if err := Collect(base, proc, 42, 11, 1796648520, failingReader{}); err == nil {
		t.Fatal("Collect returned no error")
	}
	if es, _ := os.ReadDir(filepath.Join(base, "spool")); len(es) != 0 {
		t.Errorf("spool is not empty: %v", es)
	}
}

func TestFillFindsRestartedContainer(t *testing.T) {
	var l podList
	err := json.Unmarshal([]byte(`{"items":[{
		"metadata":{"name":"web-1","namespace":"shop"},
		"status":{"containerStatuses":[{
			"name":"app","image":"app:1","imageID":"app@sha256:ab12",
			"containerID":"containerd://new",
			"lastState":{"terminated":{"containerID":"containerd://`+podID+`"}}}]}}]}`), &l)
	if err != nil {
		t.Fatal(err)
	}
	m := Meta{ContainerID: podID}
	if !l.fill(&m) || m.Pod != "web-1" || m.Namespace != "shop" || m.Container != "app" ||
		m.ImageID != "" || len(m.Errors) != 1 {
		t.Errorf("restarted container: meta = %+v", m)
	}
	cur := Meta{ContainerID: "new"}
	if !l.fill(&cur) || cur.ImageID != "app@sha256:ab12" || len(cur.Errors) != 0 {
		t.Errorf("current container: meta = %+v", cur)
	}
	if l.fill(&Meta{}) {
		t.Errorf("empty container ID matched a pod")
	}
}

// TestMetaBuild: the node agent reads the build ID from binary, after the helper ends,
// and meta.json has it under build, also when the analysis fails.
func TestMetaBuild(t *testing.T) {
	dir := t.TempDir()
	bin := []byte("a binary with no ELF header")
	os.WriteFile(filepath.Join(dir, "binary"), bin, 0o600)
	os.WriteFile(filepath.Join(dir, "core"), []byte("CORE"), 0o600)
	m := &Meta{ID: "1796648520-42"}
	card(t.Context(), dir, m)
	if err := writeMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Build struct {
			ID string `json:"id"`
		} `json:"build"`
	}
	sum := sha256.Sum256(bin)
	if err := json.Unmarshal(b, &raw); err != nil || raw.Build.ID != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("meta.json %s: want build.id sha256:%x", b, sum)
	}
}

// noEscape fails for each regular file under tree that is not under crash.
func noEscape(t *testing.T, tree, crash string) {
	t.Helper()
	filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(p, crash+string(filepath.Separator)) {
			t.Errorf("a file outside the crash folder: %s", p)
		}
		return nil
	})
}

// TestCollectMappedPaths: the helper copies no memfd, and refuses a mapped path with a
// ".." part. No file appears outside the crash folder.
func TestCollectMappedPaths(t *testing.T) {
	sandbox, proc := t.TempDir(), t.TempDir()
	base := filepath.Join(sandbox, "a", "b", "c", "d", "base")
	mf := filepath.Join(proc, "42", "map_files")
	os.MkdirAll(mf, 0o755)
	os.WriteFile(filepath.Join(mf, "a-b"), []byte("MEMFD"), 0o644)
	os.WriteFile(filepath.Join(mf, "c-d"), []byte("DOTS"), 0o644)
	os.WriteFile(filepath.Join(mf, "e-f"), []byte("LIBC"), 0o644)
	os.WriteFile(filepath.Join(proc, "42", "maps"), []byte(
		"a-b r-xp 00000000 00:01 9 /memfd:x/../../../../ESCAPE (deleted)\n"+
			"c-d r-xp 00000000 00:1f 10 /lib/../../../../../ESCAPE\n"+
			"e-f r-xp 00000000 00:1f 11 /lib/libc.so.6\n"), 0o644)
	if err := Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	crash := filepath.Join(base, "spool", "1796648520-42")
	noEscape(t, sandbox, crash)
	if b, _ := os.ReadFile(filepath.Join(crash, "root", "lib", "libc.so.6")); string(b) != "LIBC" {
		t.Errorf("libc.so.6 = %q, want the copy", b)
	}
	filepath.WalkDir(filepath.Join(crash, "root"), func(p string, d fs.DirEntry, err error) error {
		if b, _ := os.ReadFile(p); err == nil && !d.IsDir() && (string(b) == "MEMFD" || string(b) == "DOTS") {
			t.Errorf("%s was copied", p)
		}
		return nil
	})
	m, err := readMeta(crash)
	if err != nil || !strings.Contains(strings.Join(m.Errors, "\n"), `".." part`) {
		t.Errorf("meta errors %q, %v: want the refused path", m.Errors, err)
	}
}

// TestCopyMappedNoLinks: a link in the copy folder is never followed, and a copy never
// overwrites a file.
func TestCopyMappedNoLinks(t *testing.T) {
	proc, root, outside := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "victim")
	os.WriteFile(outside, []byte("KEEP"), 0o644)
	os.MkdirAll(filepath.Join(root, "lib"), 0o700)
	os.Symlink(outside, filepath.Join(root, "lib", "libc.so.6"))
	os.Symlink(filepath.Dir(outside), filepath.Join(root, "usr"))
	mf := filepath.Join(proc, "map_files")
	os.MkdirAll(mf, 0o755)
	os.WriteFile(filepath.Join(mf, "a-b"), []byte("LIBC"), 0o644)
	os.WriteFile(filepath.Join(mf, "c-d"), []byte("LIBM"), 0o644)
	os.WriteFile(filepath.Join(proc, "maps"), []byte(
		"a-b r-xp 00000000 00:1f 1 /lib/libc.so.6\n"+
			"c-d r-xp 00000000 00:1f 2 /usr/victim\n"), 0o644)
	_, _, _, errs := copyMapped(proc, root)
	if b, _ := os.ReadFile(outside); string(b) != "KEEP" {
		t.Errorf("the copy wrote through a link: victim = %q", b)
	}
	if len(errs) != 2 {
		t.Errorf("errors %q, want one for each link", errs)
	}
}

// TestAgentChecksCopies: the node agent gives gdb the copy folder only if it holds
// folders and regular files.
func TestAgentChecksCopies(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "lib"), 0o700)
	os.WriteFile(filepath.Join(root, "lib", "libc.so.6"), []byte("LIBC"), 0o600)
	if err := checkCopies(root); err != nil {
		t.Errorf("folders and regular files: %v", err)
	}
	os.Symlink("/etc", filepath.Join(root, "lib", "etc"))
	if err := checkCopies(root); err == nil {
		t.Error("a link in the copy folder gives no error")
	}
	if err := checkCopies(filepath.Join(root, "missing")); err != nil {
		t.Errorf("no copy folder: %v", err)
	}
}

// mappedProc writes a fake /proc/<pid> with one executable mapping and one map_files
// entry, with the content NEW, for each path.
func mappedProc(t *testing.T, paths ...string) string {
	t.Helper()
	proc := t.TempDir()
	mf := filepath.Join(proc, "map_files")
	os.MkdirAll(mf, 0o755)
	var maps strings.Builder
	for i, p := range paths {
		r := fmt.Sprintf("%x-%x", 2*i+16, 2*i+17)
		os.WriteFile(filepath.Join(mf, r), []byte("NEW"), 0o644)
		fmt.Fprintf(&maps, "%s r-xp 00000000 00:1f %d %s\n", r, i+1, p)
	}
	os.WriteFile(filepath.Join(proc, "maps"), []byte(maps.String()), 0o644)
	return proc
}

// TestCopyMappedParentLinkInside: a parent link that stays inside the copy folder is not
// followed either.
func TestCopyMappedParentLinkInside(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "other"), 0o700)
	os.Symlink("other", filepath.Join(root, "lib"))
	_, _, _, errs := copyMapped(mappedProc(t, "/lib/x.so"), root)
	if len(errs) != 1 {
		t.Errorf("errors %q, want one", errs)
	}
	if es, _ := os.ReadDir(filepath.Join(root, "other")); len(es) != 0 {
		t.Errorf("the copy wrote through the link lib: %v", es)
	}
}

// TestCopyMappedNoOverwrite: a copy never overwrites a file, and never follows a link
// that is the file itself, also when the link stays inside the copy folder.
func TestCopyMappedNoOverwrite(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "lib2"), 0o700)
	os.MkdirAll(filepath.Join(root, "lib3"), 0o700)
	os.WriteFile(filepath.Join(root, "lib2", "y.so"), []byte("OLD"), 0o600)
	os.WriteFile(filepath.Join(root, "keep"), []byte("KEEP"), 0o600)
	os.Symlink("../keep", filepath.Join(root, "lib3", "z.so"))
	_, _, _, errs := copyMapped(mappedProc(t, "/lib2/y.so", "/lib3/z.so"), root)
	if len(errs) != 2 {
		t.Errorf("errors %q, want two", errs)
	}
	for name, want := range map[string]string{"lib2/y.so": "OLD", "keep": "KEEP"} {
		if b, _ := os.ReadFile(filepath.Join(root, name)); string(b) != want {
			t.Errorf("%s = %q, want %q", name, b, want)
		}
	}
}

// TestCardChecksCopies: card gives gdb no sysroot when the copy folder holds a link, and
// meta.json says why.
func TestCardChecksCopies(t *testing.T) {
	var sysroots []string
	old := analyseRun
	analyseRun = func(core, binary, sysroot string) (*analyse.Crash, error) {
		sysroots = append(sysroots, sysroot)
		return nil, errors.New("no gdb in this test")
	}
	t.Cleanup(func() { analyseRun = old })
	for _, link := range []bool{false, true} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "binary"), []byte("no ELF"), 0o600)
		os.MkdirAll(filepath.Join(dir, "root", "lib"), 0o700)
		os.WriteFile(filepath.Join(dir, "root", "lib", "libc.so.6"), []byte("LIBC"), 0o600)
		if link {
			os.Symlink("/etc", filepath.Join(dir, "root", "lib", "etc"))
		}
		m := &Meta{ID: "1796648520-42"}
		card(t.Context(), dir, m)
		got := sysroots[len(sysroots)-1]
		hasErr := strings.Contains(strings.Join(m.Errors, "\n"), "the copies are not used")
		if link && (got != "" || !hasErr) {
			t.Errorf("a link in root: sysroot %q, errors %q; want no sysroot and the reason", got, m.Errors)
		}
		if !link && (got != filepath.Join(dir, "root") || hasErr) {
			t.Errorf("no link: sysroot %q, errors %q; want the copy folder", got, m.Errors)
		}
	}
}
