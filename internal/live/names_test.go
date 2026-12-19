package live

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestLiveNamesOnlyApproved: BL7 criterion 5. The controller sets the Job variable
// only for stacks and core.
func TestLiveNamesOnlyApproved(t *testing.T) {
	c := &Controller{Names: true, Image: "corectx:e2e", Namespace: "corectx", Now: func() time.Time { return now }}
	pod := pod("web-0", "n1", "u1", true)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://" + cid}}
	for _, kind := range []string{"ping", "stats", "profile", "stacks", "core"} {
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: kind, Namespace: "shop", UID: types.UID("uid-" + kind)},
			Spec: Spec{Kind: kind, Pod: "web-0"}}
		j := c.job(r, pod, analyse.Owner{Kind: "Deployment", Name: "web"})
		has := false
		for _, v := range j.Spec.Template.Spec.Containers[0].Env {
			if v.Name == "CORECTX_BASELINES_NAMES" && v.Value == "true" {
				has = true
			}
		}
		want := kind == "stacks" || kind == "core"
		if has != want {
			t.Errorf("%s Job has CORECTX_BASELINES_NAMES=%v, want %v", kind, has, want)
		}
	}
}

// TestLiveNamesOffReadsNothing: with Names false, SnapshotPID and CorePID do not read
// cmdline or environ. A stats run and a profile run do not read them either.
func TestLiveNamesOffReadsNothing(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "app", cgroupOf(cid), 20, 1000, 1, 100)
	old := openProcText
	t.Cleanup(func() { openProcText = old })
	openProcText = func(proc fs.FS, name string) ([]byte, bool, error) {
		t.Errorf("openProcText read %s", name)
		return nil, false, errors.New("names off")
	}
	d := &fakeDebugger{out: fixture(t, "gdb-uaf.txt")}
	o := snapshotOpts(d, "/bin/sh", nil)
	if _, _, err := SnapshotPID(t.Context(), p.fs(), 7, 20, "test", o, stacksMeta); err != nil {
		t.Fatal(err)
	}
	co := coreOpts(t, d, "/bin/sh", 3<<20)
	if _, _, err := CorePID(t.Context(), p.fs(), 7, 20, "test", co, coreMeta); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 0}, ResultMeta{Namespace: "shop", Pod: "web-0", Kind: "stats", Time: stacksMeta.Time}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ProfilePID(t.Context(), p.fs(), 7, 20, "test", ProfileOptions{
		Seconds: 1, Dir: t.TempDir(),
		Copy: func(int, string) (string, []byte, []Skip, error) { return "/bin/sh", nil, nil, nil },
		Run:  func(context.Context, string, []string, string) (string, error) { return "", nil },
	}, ResultMeta{Kind: "profile", Time: stacksMeta.Time}); err != nil {
		t.Fatal(err)
	}
}

// TestLiveNamesOnReads: stacks with Names true reads the two files, and keeps the name.
func TestLiveNamesOnReads(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "app", cgroupOf(cid), 20, 1000, 1, 100)
	old := openProcText
	t.Cleanup(func() { openProcText = old })
	var opened []string
	openProcText = func(proc fs.FS, name string) ([]byte, bool, error) {
		opened = append(opened, name)
		return old(proc, name)
	}
	o := snapshotOpts(&fakeDebugger{out: fixture(t, "gdb-uaf.txt")}, "/bin/sh", nil)
	o.Names = true
	files, _, err := SnapshotPID(t.Context(), p.fs(), 7, 20, "test", o, stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	if len(opened) == 0 {
		t.Fatal("stacks with names on read no cmdline and no environ")
	}
	var m ResultMeta
	if err := json.Unmarshal(files["meta.json"], &m); err != nil {
		t.Fatal(err)
	}
	if !hasName(m.Names, "SECRET") {
		t.Errorf("stacks names %+v, want the name SECRET and not the value", m.Names)
	}
}

func hasName(n *analyse.ProcNames, want string) bool {
	if n == nil {
		return false
	}
	for _, s := range append(n.Env, n.Args...) {
		if s == want {
			return true
		}
	}
	return false
}
