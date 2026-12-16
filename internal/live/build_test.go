package live

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/testbin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// copyExe returns a Copy that writes body where CopyMapped puts the executable: under its
// path in the container. The fake /proc links 7/exe to that path.
func copyExe(t *testing.T, p *fakeProc, body []byte) func(int, string) (string, []byte, []Skip, error) {
	t.Helper()
	if err := os.Symlink("/usr/bin/checkout", filepath.Join(p.dir, "7", "exe")); err != nil {
		t.Fatal(err)
	}
	return func(_ int, dir string) (string, []byte, []Skip, error) {
		dst := filepath.Join(dir, "usr", "bin", "checkout")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", nil, nil, err
		}
		return dst, nil, nil, os.WriteFile(dst, body, 0o755)
	}
}

func metaOf(t *testing.T, files map[string][]byte) ResultMeta {
	t.Helper()
	var m ResultMeta
	if err := json.Unmarshal(files["meta.json"], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestLiveMetaBuild: the stacks, core, and profile cards have a BUILD line, and meta.json
// has build. stats without full reads no executable, and meta.json says why.
func TestLiveMetaBuild(t *testing.T) {
	exe, _ := testbin.Go(t)
	body, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	check := func(kind string, files map[string][]byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if card := string(files["card.md"]); !strings.Contains(card, "\nBUILD    go "+testbin.Module+" "+testbin.Tag) {
			t.Errorf("%s card has no BUILD line:\n%s", kind, card)
		}
		if m := metaOf(t, files); m.Build == nil || !strings.HasPrefix(m.Build.ID, "go:") || m.Build.Module != testbin.Module {
			t.Errorf("%s meta.json: build %+v, want a go: ID and the module", kind, m.Build)
		}
	}
	newProc := func() *fakeProc {
		p := newFakeProc(t)
		p.add(7, 1, "checkout", cgroupOf(cid), 20, 1000, 3, 100)
		return p
	}

	p := newProc()
	o := snapshotOpts(&fakeDebugger{out: fixture(t, "dlv-deadlock.txt")}, "", nil)
	o.Dir, o.Copy = t.TempDir(), copyExe(t, p, body)
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
	check("stacks", files, err)

	p = newProc()
	o = coreOpts(t, &fakeDebugger{}, "", 3<<20)
	o.Copy = copyExe(t, p, body)
	files, _, err = Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	check("core", files, err)

	p = newProc()
	po := profileOpts(&profileRun{out: perfFixture(t)})
	po.Dir, po.Copy = t.TempDir(), copyExe(t, p, body)
	files, _, err = Profile(t.Context(), p.fs(), cid, "", po, ResultMeta{Namespace: "demo", Pod: "spin", Kind: "profile"})
	check("profile", files, err)

	p = newProc()
	files, _, err = Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, ResultMeta{Kind: "stats"})
	if err != nil {
		t.Fatal(err)
	}
	if card := string(files["card.md"]); strings.Contains(card, "BUILD") {
		t.Errorf("stats card has a BUILD line:\n%s", card)
	}
	if m := metaOf(t, files); m.Build == nil || m.Build.ID != "" || m.Build.None == "" {
		t.Errorf("stats meta.json: build %+v, want no ID and a reason", m.Build)
	}
}

// TestBuildIDHashLimits: a live Job stops the hash 30 s before its deadline, and the
// controller gives the Job its deadline.
func TestBuildIDHashLimits(t *testing.T) {
	for _, tc := range []struct {
		left time.Duration
		hash bool
	}{{29 * time.Second, false}, {5 * time.Minute, true}} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		o := snapshotOpts(&fakeDebugger{out: fixture(t, "gdb-uaf.txt")}, "", nil)
		o.Dir, o.Copy = t.TempDir(), copyExe(t, p, []byte("a file with no ELF header, so only a hash names it"))
		o.Deadline = time.Now().Add(tc.left)
		files, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
		if err != nil {
			t.Fatal(err)
		}
		b := metaOf(t, files).Build
		switch {
		case b == nil:
			t.Errorf("%s before the deadline: meta.json has no build", tc.left)
		case tc.hash && !strings.HasPrefix(b.ID, "sha256:"):
			t.Errorf("%s before the deadline: build %+v, want the hash", tc.left, b)
		case !tc.hash && (b.ID != "" || !strings.Contains(b.None, "30 s")):
			t.Errorf("%s before the deadline: build %+v, want no ID and a reason that names 30 s", tc.left, b)
		}
	}

	e := newEnv(t, nil)
	for _, spec := range []Spec{{Kind: "stacks"}, {Kind: "core"}, {Kind: "profile", Seconds: 10}} {
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"}, Spec: spec}
		r.Spec.Pod = "web-0"
		j := e.c.job(r, pod("web-0", "n1", "u1", true), analyse.Owner{})
		want := now.Add(time.Duration(*j.Spec.ActiveDeadlineSeconds) * time.Second).Format(time.RFC3339)
		got := ""
		for _, v := range j.Spec.Template.Spec.Containers[0].Env {
			if v.Name == "CORECTX_LIVE_DEADLINE" {
				got = v.Value
			}
		}
		if got != want {
			t.Errorf("%s Job: CORECTX_LIVE_DEADLINE %q, want %q", spec.Kind, got, want)
		}
	}
}
