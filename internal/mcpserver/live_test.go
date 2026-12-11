package mcpserver

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/live"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	authv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	liveUID = "0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	liveID  = "1796731140-" + liveUID // created 2026-12-08 11:59:00 UTC
)

// liveReq returns a ping request in ns with a phase.
func liveReq(name, ns, phase string) *unstructured.Unstructured {
	r := live.Request{
		TypeMeta:   metav1.TypeMeta{APIVersion: "corectx.dev/v1alpha1", Kind: "InspectRequest"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       live.Spec{Requester: "alice", Pod: "web-0", Kind: "ping"},
		Status:     live.Status{Phase: phase},
	}
	u, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&r)
	return &unstructured.Unstructured{Object: u}
}

// liveEnv starts an MCP server with the live tools on a crash store in root. The fake API
// server gives each new request the UID liveUID and the creation time of liveID.
func liveEnv(t *testing.T, root string, l *Live, objs ...runtime.Object) (*mcp.ClientSession, *dynfake.FakeDynamicClient) {
	t.Helper()
	return liveEnvWith(t, dirStore(root), Options{Live: l}, objs...)
}

// liveEnvWith is liveEnv with a store and options.
func liveEnvWith(t *testing.T, store Store, o Options, objs ...runtime.Object) (*mcp.ClientSession, *dynfake.FakeDynamicClient) {
	t.Helper()
	l := o.Live
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{live.Resource: "InspectRequestList"}, objs...)
	dyn.PrependReactor("create", "inspectrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		u := a.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		u.SetUID(liveUID)
		u.SetCreationTimestamp(metav1.NewTime(time.Unix(1796731140, 0)))
		return false, nil, nil
	})
	if l == nil {
		l = &Live{Requester: "alice", MaxOpen: 20, Wait: 2 * time.Second, Poll: 10 * time.Millisecond}
	}
	l.Dyn = dyn
	o.Live = l
	return connect(t, NewServer(store, t.TempDir(), o)), dyn
}

func connect(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// requests returns the requests in ns.
func requests(t *testing.T, dyn *dynfake.FakeDynamicClient, ns string) []live.Request {
	t.Helper()
	l, err := dyn.Resource(live.Resource).Namespace(ns).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var rs []live.Request
	for _, u := range l.Items {
		var r live.Request
		runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &r)
		rs = append(rs, r)
	}
	return rs
}

// setStatus plays the controller: once a request exists in ns, it sets its status.
func setStatus(t *testing.T, dyn *dynfake.FakeDynamicClient, ns string, s live.Status) {
	go func() {
		for range 400 {
			l, err := dyn.Resource(live.Resource).Namespace(ns).List(t.Context(), metav1.ListOptions{})
			if err == nil && len(l.Items) == 1 {
				u := l.Items[0]
				st, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&s)
				u.Object["status"] = st
				dyn.Resource(live.Resource).Namespace(ns).UpdateStatus(t.Context(), &u, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func writeLive(t *testing.T, root, id, kind, summary string) {
	dir := filepath.Join(root, "live", id)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "card.md"), []byte("PING  "+summary+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"time":"2026-12-08T12:00:00Z","namespace":"shop","pod":"web-0","kind":"`+kind+`","summary":"`+summary+`"}`), 0o644)
}

func TestMCPCreatesRequest(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), nil)
	setStatus(t, dyn, "shop", live.Status{Phase: live.Pending, Message: live.WaitingForApproval + ": a person with the approver role must approve request x in namespace shop"})
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0", "reason": "checkout is slow"})
	rs := requests(t, dyn, "shop")
	if len(rs) != 1 {
		t.Fatalf("%d requests, want 1", len(rs))
	}
	r := rs[0]
	if s := r.Spec; s.Requester != "alice" || s.Pod != "web-0" || s.Kind != "ping" || s.Reason != "checkout is slow" || s.Approval != nil {
		t.Errorf("request spec %+v", s)
	}
	for _, want := range []string{r.Name, "namespace shop", "A person with the approver role must approve", liveID, "get_live"} {
		if isErr || !strings.Contains(got, want) {
			t.Errorf("answer does not contain %q (isError %t):\n%s", want, isErr, got)
		}
	}
	for _, command := range []string{"kubectl", "patch", "approval:", "breakGlass"} {
		if strings.Contains(got, command) {
			t.Errorf("answer contains %q, a part of an approval command:\n%s", command, got)
		}
	}
}

func TestPingPodReturnsCard(t *testing.T) {
	root := t.TempDir()
	writeLive(t, root, liveID, "ping", "node n1, 46 processes")
	cs, dyn := liveEnv(t, root, nil)
	setStatus(t, dyn, "shop", live.Status{Phase: live.Done, ResultID: liveID, Message: "node n1, 46 processes"})
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	if isErr || !strings.Contains(got, "PING  node n1, 46 processes") {
		t.Errorf("isError %t, answer:\n%s", isErr, got)
	}
}

func TestMCPOpenRequestLimit(t *testing.T) {
	var objs []runtime.Object
	for i, phase := range []string{"", live.Pending, live.Running} {
		for j := range 7 {
			if i*7+j < 20 {
				objs = append(objs, liveReq(strings.ToLower(phase)+"x"+string(rune('a'+j)), "shop", phase))
			}
		}
	}
	objs = append(objs, liveReq("done", "shop", live.Done), liveReq("refused", "shop", live.Refused), liveReq("elsewhere", "other", live.Pending))
	cs, dyn := liveEnv(t, t.TempDir(), nil, objs...)
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	if !isErr || !strings.Contains(got, "20 requests are open in namespace shop") {
		t.Errorf("isError %t, answer %q; want the limit of 20", isErr, got)
	}
	if n := len(requests(t, dyn, "shop")); n != 22 {
		t.Errorf("%d requests in shop, want 22: no new one", n)
	}
	got, isErr = call(t, cs, "ping_pod", map[string]any{"namespace": "other", "pod": "web-0"})
	if isErr {
		t.Errorf("another namespace has 1 open request, and the tool failed: %s", got)
	}
}

func TestStdioRequestIdentity(t *testing.T) {
	kube := kubefake.NewClientset()
	kube.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: "alice@example.com"}}}, nil
	})
	user, err := live.WhoAmI(t.Context(), kube)
	if err != nil {
		t.Fatal(err)
	}
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: user, MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	if rs := requests(t, dyn, "shop"); len(rs) != 1 || rs[0].Spec.Requester != "alice@example.com" {
		t.Errorf("requests %+v; want one with requester alice@example.com", rs)
	}
}

// TestLiveToolsListed is the server part of criterion 18. cmd/corectx decides when to
// pass a Live.
func TestLiveToolsListed(t *testing.T) {
	names := func(cs *mcp.ClientSession) []string {
		res, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, tool := range res.Tools {
			n = append(n, tool.Name)
		}
		return n
	}
	without := strings.Join(names(connect(t, NewWithLive(dirStore(t.TempDir()), t.TempDir(), nil))), " ")
	cs, _ := liveEnv(t, t.TempDir(), nil)
	with := strings.Join(names(cs), " ")
	for _, tool := range []string{"ping_pod", "get_live", "list_live"} {
		if strings.Contains(without, tool) || !strings.Contains(with, tool) {
			t.Errorf("%s: without Live %q, with Live %q", tool, without, with)
		}
	}
}

func TestListCrashesSkipsLive(t *testing.T) {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	writeLive(t, root, liveID, "ping", "node n1, 46 processes")
	cs, _ := liveEnv(t, root, nil)
	got, _ := call(t, cs, "list_crashes", nil)
	uris, _ := resourceURIs(t, cs)
	if strings.Contains(got, "live") || strings.Contains(strings.Join(uris, " "), "live") || !strings.Contains(got, "1796653023-10255") {
		t.Errorf("list_crashes:\n%s\nresources: %v", got, uris)
	}
}

func TestLiveIDChecked(t *testing.T) {
	cs, _ := liveEnv(t, t.TempDir(), nil)
	for _, id := range []string{"../etc", "live/../x", "1796731140-../../etc", "abc", liveID + "/../x", strings.ToUpper(liveID)} {
		got, isErr := call(t, cs, "get_live", map[string]any{"id": id})
		if !isErr || !strings.Contains(got, "bad live ID") {
			t.Errorf("get_live %q: isError %t, %q; want bad live ID", id, isErr, got)
		}
	}
	got, isErr := call(t, cs, "get_live", map[string]any{"id": liveID})
	if !isErr || strings.Contains(got, "bad live ID") || !strings.Contains(got, "no live result") {
		t.Errorf("get_live of a good ID with no result: isError %t, %q", isErr, got)
	}
}

func TestGetLiveAfterTimeout(t *testing.T) {
	root := t.TempDir()
	cs, dyn := liveEnv(t, root, &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	rs := requests(t, dyn, "shop")
	if isErr || len(rs) != 1 || !strings.Contains(got, rs[0].Name) || !strings.Contains(got, liveID) || !strings.Contains(got, "get_live") {
		t.Fatalf("after the time limit: isError %t:\n%s", isErr, got)
	}
	got, isErr = call(t, cs, "get_live", map[string]any{"id": liveID})
	if isErr || !strings.Contains(got, rs[0].Name) || !strings.Contains(got, "not ready") {
		t.Errorf("get_live before the result: isError %t:\n%s", isErr, got)
	}
	writeLive(t, root, liveID, "ping", "node n1, 46 processes")
	got, isErr = call(t, cs, "get_live", map[string]any{"id": liveID})
	if isErr || !strings.Contains(got, "PING  node n1, 46 processes") {
		t.Errorf("get_live after the result: isError %t:\n%s", isErr, got)
	}
}

func TestListLive(t *testing.T) {
	root := t.TempDir()
	writeLive(t, root, "1796731000-"+liveUID, "ping", "node n1, 40 processes")
	writeLive(t, root, "1796731200-"+liveUID, "ping", "node n2, 42 processes")
	writeLive(t, root, "1796731100-"+liveUID, "ping", "node n3, 41 processes")
	os.MkdirAll(filepath.Join(root, "live", "notes"), 0o755)
	cs, _ := liveEnv(t, root, nil)
	got, isErr := call(t, cs, "list_live", nil)
	i2, i3, i1 := strings.Index(got, "1796731200-"), strings.Index(got, "1796731100-"), strings.Index(got, "1796731000-")
	if isErr || i2 < 0 || i3 < i2 || i1 < i3 || strings.Contains(got, "notes") || !strings.Contains(got, "node n2, 42 processes") {
		t.Errorf("list_live, want newest first, no bad folder:\n%s", got)
	}
}

// TestGetLiveInOneNamespace: a stdio user often has the requester role in one namespace
// only, so get_live must work with a namespace and no list across the cluster.
func TestGetLiveInOneNamespace(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	dyn.PrependReactor("list", "inspectrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(live.Resource.GroupResource(), "", errors.New("no list across the cluster"))
		}
		return false, nil, nil
	})
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	if isErr || !strings.Contains(got, `namespace "shop"`) {
		t.Fatalf("ping_pod: isError %t; want get_live with namespace \"shop\" in the answer:\n%s", isErr, got)
	}
	got, isErr = call(t, cs, "get_live", map[string]any{"id": liveID, "namespace": "shop"})
	if isErr || !strings.Contains(got, "not ready") {
		t.Errorf("get_live with a namespace: isError %t:\n%s", isErr, got)
	}
	got, isErr = call(t, cs, "get_live", map[string]any{"id": liveID})
	if !isErr || !strings.Contains(got, "pass the namespace") {
		t.Errorf("get_live without a namespace, and no list across the cluster: isError %t, %q; want a hint to pass the namespace", isErr, got)
	}
	got, isErr = call(t, cs, "get_live", map[string]any{"id": liveID, "namespace": "a/b"})
	if !isErr || !strings.Contains(got, "bad namespace") {
		t.Errorf("get_live with a bad namespace: isError %t, %q", isErr, got)
	}
}

func TestPingPodChecksNamespace(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), nil)
	for _, ns := range []string{"", "Shop", "a/b", "../x", strings.Repeat("a", 64)} {
		got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": ns, "pod": "web-0"})
		if !isErr || !strings.Contains(got, "bad namespace") {
			t.Errorf("ping_pod in namespace %q: isError %t, %q; want bad namespace", ns, isErr, got)
		}
	}
	if l, _ := dyn.Resource(live.Resource).List(t.Context(), metav1.ListOptions{}); len(l.Items) != 0 {
		t.Errorf("%d requests, want none", len(l.Items))
	}
}

func TestPingPodCreateErrorCut(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), nil)
	dyn.PrependReactor("create", "inspectrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("admission webhook said: " + strings.Repeat("x", 5000))
	})
	got, isErr := call(t, cs, "ping_pod", map[string]any{"namespace": "shop", "pod": "web-0"})
	if !isErr || len(got) > 400 || !strings.Contains(got, "admission webhook said") {
		t.Errorf("isError %t, %d characters; want the start of the error, 400 characters at most", isErr, len(got))
	}
}

func TestProcessStats(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	for _, seconds := range []int{-1, 31, 60} {
		got, isErr := call(t, cs, "process_stats", map[string]any{"namespace": "shop", "pod": "web-0", "seconds": seconds})
		if !isErr || !strings.Contains(got, "1 to 30") {
			t.Errorf("seconds %d: isError %t, %q; want an error that names 1 to 30", seconds, isErr, got)
		}
	}
	if n := len(requests(t, dyn, "shop")); n != 0 {
		t.Fatalf("%d requests after bad input, want 0", n)
	}
	got, isErr := call(t, cs, "process_stats", map[string]any{"namespace": "shop", "pod": "web-0", "container": "app", "process": "java", "full": true})
	rs := requests(t, dyn, "shop")
	if isErr || len(rs) != 1 {
		t.Fatalf("isError %t, %d requests:\n%s", isErr, len(rs), got)
	}
	if s := rs[0].Spec; s.Kind != "stats" || s.Seconds != 10 || !s.Full || s.Container != "app" || s.Process != "java" || s.Requester != "alice" {
		t.Errorf("request spec %+v; want stats for 10 s, full, app, java", s)
	}
	if !strings.HasPrefix(rs[0].Name, "stats-") {
		t.Errorf("request name %q, want stats-...", rs[0].Name)
	}
}

func TestLiveToolWrongKind(t *testing.T) {
	root := t.TempDir()
	statsID, pingID := "1796731200-"+liveUID, "1796731100-"+liveUID
	writeLive(t, root, statsID, "stats", "java 50.0% CPU")
	writeLive(t, root, pingID, "ping", "node n1, 46 processes")
	cs, _ := liveEnv(t, root, nil)
	for _, tt := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_thread", map[string]any{"id": statsID, "thread": "1"}, "a stats result has no stacks"},
		{"get_frame", map[string]any{"id": statsID, "thread": "1", "frame": 0}, "a stats result has no stacks"},
		{"get_locals", map[string]any{"id": statsID, "thread": "1", "frame": 0}, "a stats result has no stacks"},
		{"get_thread", map[string]any{"id": pingID, "thread": "1"}, "a ping result has no stacks"},
		{"compare_crashes", map[string]any{"a": statsID, "b": "1796653023-10255"}, "a stats result has no stacks"},
	} {
		got, isErr := call(t, cs, tt.tool, tt.args)
		if !isErr || !strings.Contains(got, tt.want) {
			t.Errorf("%s %v: isError %t, %q; want %q", tt.tool, tt.args, isErr, got, tt.want)
		}
	}
}

func TestSnapshotStacksTool(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	got, isErr := call(t, cs, "snapshot_stacks", map[string]any{"namespace": "shop", "pod": "web-0", "container": "app", "reason": "slow"})
	rs := requests(t, dyn, "shop")
	if isErr || len(rs) != 1 {
		t.Fatalf("isError %t, %d requests:\n%s", isErr, len(rs), got)
	}
	if s := rs[0].Spec; s.Kind != "stacks" || s.Container != "app" || s.Reason != "slow" || !strings.HasPrefix(rs[0].Name, "stacks-") {
		t.Errorf("request %s, spec %+v", rs[0].Name, s)
	}
}

// TestGetThreadLive: get_thread and compare_crashes read the stacks of a snapshot.
func TestGetThreadLive(t *testing.T) {
	root := t.TempDir()
	stacksID := "1796731300-" + liveUID
	writeLive(t, root, stacksID, "stacks", "stacks of uaf")
	b, _ := json.Marshal(uafCrash("apply_fill"))
	os.WriteFile(filepath.Join(root, "live", stacksID, "crash.json"), b, 0o644)
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	cs, _ := liveEnv(t, root, nil)
	got, isErr := call(t, cs, "get_thread", map[string]any{"id": stacksID, "thread": "1"})
	if isErr || !strings.Contains(got, "#0   apply_fill at /src/uaf.c:34") {
		t.Errorf("get_thread on a snapshot: isError %t:\n%s", isErr, got)
	}
	got, isErr = call(t, cs, "compare_crashes", map[string]any{"a": stacksID, "b": "1796653023-10255"})
	if isErr || !strings.Contains(got, "stacks in both") {
		t.Errorf("compare_crashes with a snapshot: isError %t:\n%s", isErr, got)
	}
	for _, tool := range []string{"get_frame", "get_locals"} {
		got, isErr = call(t, cs, tool, map[string]any{"id": stacksID, "thread": "1", "frame": 0})
		if !isErr || !strings.Contains(got, "use snapshot_core") {
			t.Errorf("%s on a snapshot: isError %t, %q; want use snapshot_core", tool, isErr, got)
		}
	}
}

func TestProfileSeconds(t *testing.T) {
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond})
	for _, seconds := range []int{-1, 61, 600} {
		got, isErr := call(t, cs, "profile_cpu", map[string]any{"namespace": "shop", "pod": "web-0", "seconds": seconds})
		if !isErr || !strings.Contains(got, "1 to 60") {
			t.Errorf("seconds %d: isError %t, %q; want an error that names 1 to 60", seconds, isErr, got)
		}
	}
	if n := len(requests(t, dyn, "shop")); n != 0 {
		t.Fatalf("%d requests after bad input", n)
	}
	got, isErr := call(t, cs, "profile_cpu", map[string]any{"namespace": "shop", "pod": "web-0", "container": "app"})
	rs := requests(t, dyn, "shop")
	if isErr || len(rs) != 1 || rs[0].Spec.Kind != "profile" || rs[0].Spec.Seconds != 10 || !strings.HasPrefix(rs[0].Name, "profile-") {
		t.Errorf("isError %t, %+v:\n%s", isErr, rs, got)
	}
}

// TestSnapshotCoreListed: the MCP server lists snapshot_core only with Live.AllowCore, and
// the tool asks for a core.
func TestSnapshotCoreListed(t *testing.T) {
	has := func(cs *mcp.ClientSession) bool {
		res, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(res.Tools, func(tool *mcp.Tool) bool { return tool.Name == "snapshot_core" })
	}
	cs, _ := liveEnv(t, t.TempDir(), nil)
	if has(cs) {
		t.Error("snapshot_core is listed without AllowCore")
	}
	cs, dyn := liveEnv(t, t.TempDir(), &Live{Requester: "alice", MaxOpen: 20, Wait: 50 * time.Millisecond, Poll: 10 * time.Millisecond, AllowCore: true})
	if !has(cs) {
		t.Fatal("snapshot_core is not listed with AllowCore")
	}
	got, isErr := call(t, cs, "snapshot_core", map[string]any{"namespace": "shop", "pod": "web-0", "reason": "leak"})
	if rs := requests(t, dyn, "shop"); isErr || len(rs) != 1 || rs[0].Spec.Kind != "core" || rs[0].Spec.Reason != "leak" || !strings.HasPrefix(rs[0].Name, "core-") {
		t.Errorf("snapshot_core: isError %t, %d requests %+v:\n%s", isErr, len(rs), rs, got)
	}
}
