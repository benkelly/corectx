package capture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	podID  = "1111111111111111111111111111111111111111111111111111111111111111"
	nodeID = "2222222222222222222222222222222222222222222222222222222222222222"
)

func TestCollect(t *testing.T) {
	base, proc := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(proc, "42"), 0o755)
	os.WriteFile(filepath.Join(proc, "42", "cgroup"), []byte("0::/docker/"+nodeID+"/kubelet.slice/cri-containerd-"+podID+".scope\n"), 0o644)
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
		len(m.Errors) != 1 || !strings.HasPrefix(m.Errors[0], "skipped /lib/huge.so") {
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
