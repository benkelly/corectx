package live

import (
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestLiveNamesOnlyApproved: BL7 criterion 5. A live Job reads cmdline and environ
// only for stacks and core, and only when baselines.names is on. ping, profile, and
// stats do not read them.
func TestLiveNamesOnlyApproved(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "app", cgroupOf(cid), 20, 1000, 1, 100)
	old := openProcText
	t.Cleanup(func() { openProcText = old })
	var opened []string
	openProcText = func(proc fs.FS, name string) ([]byte, bool, error) {
		opened = append(opened, name)
		return old(proc, name)
	}
	for _, kind := range []string{"ping", "profile", "stats"} {
		opened = nil
		if _, err := ReadKindNames(kind, true, p.fs(), 7); err != nil {
			t.Fatal(err)
		}
		if len(opened) != 0 {
			t.Errorf("%s read %v, want no cmdline and no environ", kind, opened)
		}
	}
	got, err := ReadKindNames("stacks", true, p.fs(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !hasName(got, "SECRET") {
		t.Errorf("stacks names %+v, want the name SECRET and not the value", got)
	}
	if got != nil && strings.Contains(strings.Join(append(got.Env, got.Args...), "\n"), "hunter2") {
		t.Errorf("stacks names hold a value: %+v", got)
	}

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
