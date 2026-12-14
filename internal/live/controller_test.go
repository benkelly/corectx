package live

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

type env struct {
	c    *Controller
	kube *kubefake.Clientset
	dyn  *dynfake.FakeDynamicClient
	logs *bytes.Buffer
}

func pod(name, node, uid string, optIn bool) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID(uid)},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if optIn {
		p.Annotations = map[string]string{"corectx.dev/inspect": "true"}
	}
	return p
}

func policy(failure admissionv1.FailurePolicyType, action admissionv1.ValidationAction) []runtime.Object {
	return []runtime.Object{
		&admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "corectx-inspectrequest"},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: &failure,
				Validations: []admissionv1.Validation{{Expression: "true"}}}},
		&admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "corectx-inspectrequest"},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "corectx-inspectrequest",
				ValidationActions: []admissionv1.ValidationAction{action}}},
	}
}

// req returns a request from alice, created one minute ago.
func req(name, podName, kind string, mods ...func(*Request)) *unstructured.Unstructured {
	r := Request{
		TypeMeta: metav1.TypeMeta{APIVersion: "corectx.dev/v1alpha1", Kind: "InspectRequest"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID("uid-" + name),
			CreationTimestamp: metav1.NewTime(now.Add(-time.Minute))},
		Spec: Spec{Requester: "alice", Pod: podName, Kind: kind},
	}
	for _, m := range mods {
		m(&r)
	}
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&r)
	if err != nil {
		panic(err)
	}
	return &unstructured.Unstructured{Object: u}
}

func approvedBy(by, podUID string) func(*Request) {
	return func(r *Request) {
		r.Spec.Approval = &Approval{By: by, PodUID: podUID}
		r.Status.PodUID = podUID
	}
}

func newEnv(t *testing.T, kubeObjs []runtime.Object, reqs ...*unstructured.Unstructured) *env {
	t.Helper()
	var objs []runtime.Object
	for _, r := range reqs {
		objs = append(objs, r)
	}
	logs := &bytes.Buffer{}
	e := &env{
		kube: kubefake.NewClientset(kubeObjs...),
		dyn: dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{Resource: "InspectRequestList"}, objs...),
		logs: logs,
	}
	e.c = &Controller{Kube: e.kube, Dyn: e.dyn, Namespace: "corectx", Image: "corectx:test",
		AutoApprove: []string{"ping", "stats"}, RequestTTL: 15 * time.Minute, KeepRequests: 24 * time.Hour,
		MaxJobsPerNode: 2, MaxJobsPerCluster: 10, MaxPause: 5 * time.Second, Events: slog.New(slog.NewJSONHandler(logs, nil)),
		Now: func() time.Time { return now }}
	return e
}

// withPolicy adds an active admission policy to the cluster objects.
func withPolicy(objs ...runtime.Object) []runtime.Object {
	return append(objs, policy(admissionv1.Fail, admissionv1.Deny)...)
}

func (e *env) reconcile(t *testing.T) time.Duration {
	t.Helper()
	next, err := e.c.Reconcile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func (e *env) get(t *testing.T, name string) Request {
	t.Helper()
	u, err := e.dyn.Resource(Resource).Namespace("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	var r Request
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) jobs(t *testing.T) []batchv1.Job {
	t.Helper()
	l, err := e.kube.BatchV1().Jobs("corectx").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// jobFor returns the Job of one request, or nil.
func (e *env) jobFor(t *testing.T, name string) *batchv1.Job {
	t.Helper()
	for _, j := range e.jobs(t) {
		if j.Labels["corectx.dev/request-uid"] == "uid-"+name {
			return &j
		}
	}
	return nil
}

// finishJob marks the Job of one request as ended, with one pod and its termination message.
func (e *env) finishJob(t *testing.T, name, message string, ok bool) {
	t.Helper()
	j := e.jobFor(t, name)
	if j == nil {
		t.Fatalf("no Job for %s", name)
	}
	cond, code := batchv1.JobComplete, int32(0)
	if ok {
		j.Status.Succeeded = 1
	} else {
		cond, code = batchv1.JobFailed, 1
		j.Status.Failed = 1
	}
	j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("corectx").UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-x", Namespace: "corectx", Labels: map[string]string{batchv1.JobNameLabel: j.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "inspect",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}}}},
	}
	if _, err := e.kube.CoreV1().Pods("corectx").Create(t.Context(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func wantPhase(t *testing.T, r Request, phase, message string) {
	t.Helper()
	if r.Status.Phase != phase || !strings.Contains(r.Status.Message, message) {
		t.Errorf("%s: phase %q, message %q; want %q with %q", r.Name, r.Status.Phase, r.Status.Message, phase, message)
	}
}

func TestControllerRevalidates(t *testing.T) {
	bad := map[string]func(*Request){
		"pod-space":     func(r *Request) { r.Spec.Pod = "web 0" },
		"kind-shell":    func(r *Request) { r.Spec.Kind = "shell" },
		"seconds-ping":  func(r *Request) { r.Spec.Seconds = 5 },
		"seconds-range": func(r *Request) { r.Spec.Kind, r.Spec.Seconds = "profile", 1000 },
		"full-ping":     func(r *Request) { r.Spec.Full = true },
		"process-slash": func(r *Request) { r.Spec.Process = "../x" },
		"container":     func(r *Request) { r.Spec.Container = "a/b" },
		"reason-long":   func(r *Request) { r.Spec.Reason = strings.Repeat("x", 501) },
		"requester":     func(r *Request) { r.Spec.Requester = "" },
		"owner": func(r *Request) {
			r.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "gone", UID: "x"}}
		},
		"finalizer":     func(r *Request) { r.Finalizers = []string{"example.com/keep"} },
		"self-approval": func(r *Request) { r.Spec.Approval = &Approval{By: "alice", PodUID: "u1"}; r.Status.PodUID = "u1" },
	}
	var reqs []*unstructured.Unstructured
	for name, mod := range bad {
		reqs = append(reqs, req(name, "web-0", "ping", mod))
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), reqs...)
	e.reconcile(t)
	for name := range bad {
		wantPhase(t, e.get(t, name), Refused, "bad request")
	}
	if n := len(e.jobs(t)); n != 0 {
		t.Errorf("%d Jobs, want 0", n)
	}
}

func TestControllerWaitsForApproval(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true), pod("web-1", "n1", "u2", true)),
		req("stacks", "web-0", "stacks"),
		req("full", "web-0", "stats", func(r *Request) { r.Spec.Full = true }),
		req("ping", "web-1", "ping"))
	e.c.AutoApprove = append(e.c.AutoApprove, "stacks") // a kind with capabilities still needs an approval
	e.reconcile(t)
	wantPhase(t, e.get(t, "stacks"), Pending, "approval")
	wantPhase(t, e.get(t, "full"), Pending, "approval")
	wantPhase(t, e.get(t, "ping"), Running, "")
	if js := e.jobs(t); len(js) != 1 || e.jobFor(t, "ping") == nil {
		t.Errorf("%d Jobs, want 1 for the ping", len(js))
	}
}

func TestControllerExpiry(t *testing.T) {
	old := func(age time.Duration) func(*Request) {
		return func(r *Request) { r.CreationTimestamp = metav1.NewTime(now.Add(-age)) }
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true), pod("web-1", "n1", "u2", true)),
		req("expired", "web-0", "stacks", old(16*time.Minute)),
		req("fresh", "web-1", "stacks", old(time.Minute)))
	next := e.reconcile(t)
	wantPhase(t, e.get(t, "expired"), Refused, "expired")
	wantPhase(t, e.get(t, "fresh"), Pending, "approval")
	if next != 14*time.Minute {
		t.Errorf("next wake in %v, want 14m0s, when the fresh request expires", next)
	}
}

func TestControllerRunsOnce(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.reconcile(t)
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Running, "")
	e.finishJob(t, "r1", "node n1, 46 processes", true)
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Done, "46 processes")

	restarted := *e.c
	if _, err := restarted.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantPhase(t, e.get(t, "r1"), Done, "46 processes")
	if n := len(e.jobs(t)); n != 1 {
		t.Errorf("%d Jobs after a restart, want 1", n)
	}
}

// TestControllerRunsOnceAfterCrash: the controller created the Job, then stopped before it
// wrote the status. The next controller must find that Job, not start a second one.
func TestControllerRunsOnceAfterCrash(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.reconcile(t)
	j := e.jobFor(t, "r1")
	if j == nil {
		t.Fatal("no Job")
	}
	u, _ := e.dyn.Resource(Resource).Namespace("shop").Get(t.Context(), "r1", metav1.GetOptions{})
	unstructured.SetNestedField(u.Object, Pending, "status", "phase")
	e.dyn.Resource(Resource).Namespace("shop").UpdateStatus(t.Context(), u, metav1.UpdateOptions{})
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Running, "")
	if n := len(e.jobs(t)); n != 1 {
		t.Errorf("%d Jobs, want 1", n)
	}
}

// TestControllerJobAlreadyExists: a Job with the name of the request exists, but the list
// of inspection Jobs does not show it. The create fails, and the controller must use it.
func TestControllerJobAlreadyExists(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	other := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "corectx-inspect-uid-r1", Namespace: "corectx"}}
	if _, err := e.kube.BatchV1().Jobs("corectx").Create(t.Context(), other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t)
	r := e.get(t, "r1")
	wantPhase(t, r, Running, "")
	if n := len(e.jobs(t)); n != 1 || r.Status.JobName != "corectx-inspect-uid-r1" {
		t.Errorf("%d Jobs, jobName %q; want 1 and corectx-inspect-uid-r1", n, r.Status.JobName)
	}
}

func TestControllerRefusesWithoutOptIn(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", false)), req("r1", "web-0", "ping"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "pod is not opted in")
	if n := len(e.jobs(t)); n != 0 {
		t.Errorf("%d Jobs, want 0", n)
	}
}

func TestControllerPodUIDChanged(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u2", true), pod("web-1", "n1", "u3", true)),
		req("r1", "web-0", "ping", approvedBy("bob", "u1")),
		req("r2", "web-1", "ping", func(r *Request) {
			r.Spec.Approval = &Approval{By: "bob", PodUID: "u9"}
			r.Status.PodUID = "u3" // the status names this pod, the approval another one
		}))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "pod UID changed")
	wantPhase(t, e.get(t, "r2"), Refused, "pod UID changed")
	if n := len(e.jobs(t)); n != 0 {
		t.Errorf("%d Jobs, want 0", n)
	}
}

func TestControllerJobLimits(t *testing.T) {
	t.Run("pod", func(t *testing.T) {
		e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("a", "web-0", "ping"), req("b", "web-0", "ping"))
		e.reconcile(t)
		wantPhase(t, e.get(t, "a"), Running, "")
		wantPhase(t, e.get(t, "b"), Pending, "limit")
		e.finishJob(t, "a", "node n1, 3 processes", true)
		e.reconcile(t)
		wantPhase(t, e.get(t, "b"), Running, "")
	})
	t.Run("node", func(t *testing.T) {
		e := newEnv(t, withPolicy(pod("p1", "n1", "u1", true), pod("p2", "n1", "u2", true), pod("p3", "n1", "u3", true)),
			req("a", "p1", "ping"), req("b", "p2", "ping"), req("c", "p3", "ping"))
		e.reconcile(t)
		if n := len(e.jobs(t)); n != 2 {
			t.Errorf("%d Jobs on one node, want 2", n)
		}
		wantPhase(t, e.get(t, "c"), Pending, "limit")
	})
	t.Run("cluster", func(t *testing.T) {
		e := newEnv(t, withPolicy(pod("p1", "n1", "u1", true), pod("p2", "n2", "u2", true), pod("p3", "n3", "u3", true), pod("p4", "n4", "u4", true)),
			req("a", "p1", "ping"), req("b", "p2", "ping"), req("c", "p3", "ping"), req("d", "p4", "ping"))
		e.c.MaxJobsPerCluster = 3
		e.reconcile(t)
		if n := len(e.jobs(t)); n != 3 {
			t.Errorf("%d Jobs in the cluster, want 3", n)
		}
		wantPhase(t, e.get(t, "d"), Pending, "limit")
	})
}

func TestControllerDeletesOldRequests(t *testing.T) {
	finished := func(age time.Duration) func(*Request) {
		return func(r *Request) {
			at := metav1.NewTime(now.Add(-age))
			r.Status = Status{Phase: Done, PodUID: "u1", FinishedAt: &at}
		}
	}
	noTime := func(r *Request) {
		r.CreationTimestamp = metav1.NewTime(now.Add(-25 * time.Hour))
		r.Status = Status{Phase: Refused}
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)),
		req("old", "web-0", "ping", finished(25*time.Hour)), req("new", "web-0", "ping", finished(time.Hour)),
		req("no-time", "web-0", "ping", noTime))
	next := e.reconcile(t)
	if _, err := e.dyn.Resource(Resource).Namespace("shop").Get(t.Context(), "no-time", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("a final request with no finishedAt, created 25 h ago: %v, want it deleted", err)
	}
	if _, err := e.dyn.Resource(Resource).Namespace("shop").Get(t.Context(), "old", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("old request: %v, want it deleted", err)
	}
	e.get(t, "new")
	if next != 23*time.Hour {
		t.Errorf("next wake in %v, want 23h0m0s", next)
	}
}

func TestControllerJobSpec(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.reconcile(t)
	if j := e.jobFor(t, "r1"); j == nil || j.Spec.Template.Spec.NodeName != "n1" {
		t.Fatalf("the ping Job is missing or on the wrong node: %+v", j)
	}
	p := pod("web-0", "n1", "u1", true)
	pt := []corev1.Capability{"DAC_READ_SEARCH", "SYS_PTRACE"}
	// KILL resumes a target that a dead debugger left stopped. DAC_OVERRIDE opens
	// /proc/<pid>/mem of a target with another user ID.
	stop := append(slices.Clone(pt), "KILL", "DAC_OVERRIDE")
	for _, tt := range []struct {
		name string
		spec Spec
		caps []corev1.Capability
	}{
		{"ping", Spec{Kind: "ping"}, nil},
		{"stats", Spec{Kind: "stats", Seconds: 5}, nil},
		{"stats full", Spec{Kind: "stats", Full: true}, pt},
		{"stacks", Spec{Kind: "stacks"}, stop},
		{"core", Spec{Kind: "core"}, stop},
		{"profile", Spec{Kind: "profile", Seconds: 10}, append(slices.Clone(pt), "PERFMON")},
	} {
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"}, Spec: tt.spec}
		r.Spec.Pod = "web-0"
		j := e.c.job(r, p, analyse.Owner{})
		ps := j.Spec.Template.Spec
		var problems []string
		check := func(ok bool, what string) {
			if !ok {
				problems = append(problems, what)
			}
		}
		check(j.Namespace == "corectx", "namespace corectx")
		check(ps.NodeName == "n1", "nodeName")
		check(ps.HostPID, "hostPID")
		check(j.Spec.BackoffLimit != nil && *j.Spec.BackoffLimit == 0, "backoffLimit 0")
		check(j.Spec.ActiveDeadlineSeconds != nil && *j.Spec.ActiveDeadlineSeconds > 0, "a deadline")
		check(j.Spec.TTLSecondsAfterFinished != nil && *j.Spec.TTLSecondsAfterFinished > 0, "a TTL")
		check(ps.AutomountServiceAccountToken != nil && !*ps.AutomountServiceAccountToken, "no token")
		check(ps.RestartPolicy == corev1.RestartPolicyNever, "restartPolicy Never")
		check(ps.SecurityContext != nil && ps.SecurityContext.SeccompProfile != nil &&
			ps.SecurityContext.SeccompProfile.Type == corev1.SeccompProfileTypeRuntimeDefault, "RuntimeDefault seccomp")
		check(len(ps.Containers) == 1, "one container")
		if len(tt.caps) == 0 {
			sc := ps.SecurityContext
			check(sc != nil && sc.RunAsNonRoot != nil && *sc.RunAsNonRoot && sc.RunAsUser != nil && *sc.RunAsUser == 65534 &&
				sc.RunAsGroup != nil && *sc.RunAsGroup == 65534, "user and group 65534 for a kind with no capabilities")
		}
		if len(ps.Containers) == 1 {
			sc := ps.Containers[0].SecurityContext
			check(sc != nil && (sc.Privileged == nil || !*sc.Privileged), "not privileged")
			check(sc != nil && sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation, "no privilege escalation")
			check(sc != nil && sc.Capabilities != nil && slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}), "drop ALL")
			check(sc != nil && sc.Capabilities != nil && slices.Equal(sc.Capabilities.Add, tt.caps), "capabilities "+capNames(tt.caps))
			check(ps.Containers[0].Image == "corectx:test", "the controller's image")
		}
		if len(problems) > 0 {
			t.Errorf("%s Job: want %s\n%+v", tt.name, strings.Join(problems, ", "), j)
		}
	}
}

// TestJobLabelsLongNodeName: a node name can have 253 characters, a label value 63.
func TestJobLabelsLongNodeName(t *testing.T) {
	e := newEnv(t, nil)
	long := strings.Repeat("n", 100)
	j := e.c.job(&Request{ObjectMeta: metav1.ObjectMeta{UID: "uid-r1"}, Spec: Spec{Kind: "ping"}}, pod("web-0", long, "u1", true), analyse.Owner{})
	for k, v := range j.Labels {
		if len(v) > 63 {
			t.Errorf("label %s has %d characters, the limit is 63", k, len(v))
		}
	}
	if j.Spec.Template.Spec.NodeName != long {
		t.Errorf("nodeName %q", j.Spec.Template.Spec.NodeName)
	}
}

func capNames(cs []corev1.Capability) string {
	if len(cs) == 0 {
		return "none"
	}
	var s []string
	for _, c := range cs {
		s = append(s, string(c))
	}
	return strings.Join(s, " ")
}

func TestControllerRefusesWithoutPolicy(t *testing.T) {
	for name, objs := range map[string][]runtime.Object{
		"no policy":      nil,
		"Warn binding":   policy(admissionv1.Fail, admissionv1.Warn),
		"Ignore failure": policy(admissionv1.Ignore, admissionv1.Deny),
		"no binding":     policy(admissionv1.Fail, admissionv1.Deny)[:1],
		"binding with matchResources": func() []runtime.Object {
			objs := policy(admissionv1.Fail, admissionv1.Deny)
			objs[1].(*admissionv1.ValidatingAdmissionPolicyBinding).Spec.MatchResources = &admissionv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"audited": "true"}}}
			return objs
		}(),
		"policy with no validations": func() []runtime.Object {
			objs := policy(admissionv1.Fail, admissionv1.Deny)
			objs[0].(*admissionv1.ValidatingAdmissionPolicy).Spec.Validations = nil
			return objs
		}(),
	} {
		e := newEnv(t, append(objs, pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
		e.reconcile(t)
		r := e.get(t, "r1")
		if r.Status.Phase != Refused || !strings.Contains(r.Status.Message, "admission policy") || len(e.jobs(t)) != 0 {
			t.Errorf("%s: phase %q, message %q, %d Jobs; want Refused, no Job", name, r.Status.Phase, r.Status.Message, len(e.jobs(t)))
		}
	}
}

func TestLiveRequestEvent(t *testing.T) {
	breakGlass := func(r *Request) {
		r.Spec.Approval = &Approval{By: "alice", BreakGlass: true, PodUID: "u1"}
		r.Status.PodUID = "u1"
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true), pod("web-1", "n1", "u2", true), pod("web-2", "n1", "u3", false)),
		req("glass", "web-0", "ping", breakGlass), req("plain", "web-1", "ping", approvedBy("bob", "u2")), req("refused", "web-2", "ping"))
	e.reconcile(t)
	e.finishJob(t, "glass", "node n1, 46 processes", true)
	e.finishJob(t, "plain", "node n1, 46 processes", true)
	e.reconcile(t)

	events := map[string]map[string]any{}
	for line := range strings.Lines(e.logs.String()) {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "live request" {
			if _, dup := events[m["request"].(string)]; dup {
				t.Errorf("two events for %s", m["request"])
			}
			events[m["request"].(string)] = m
		}
	}
	want := map[string]map[string]any{
		"glass":   {"level": "ERROR", "requester": "alice", "approver": "alice", "breakGlass": true, "podUID": "u1", "kind": "ping", "result": Done},
		"plain":   {"level": "INFO", "requester": "alice", "approver": "bob", "breakGlass": false, "podUID": "u2", "kind": "ping", "result": Done},
		"refused": {"level": "INFO", "requester": "alice", "kind": "ping", "result": Refused},
	}
	for name, fields := range want {
		for k, v := range fields {
			if got := events[name][k]; got != v {
				t.Errorf("event of %s: %s = %v, want %v. Log:\n%s", name, k, got, v, e.logs.String())
			}
		}
	}
	evs, _ := e.kube.CoreV1().Events("shop").List(t.Context(), metav1.ListOptions{})
	if len(evs.Items) != 1 || evs.Items[0].InvolvedObject.Name != "web-0" || evs.Items[0].Type != corev1.EventTypeWarning {
		t.Errorf("pod Events: %+v; want one Warning on web-0 for the break-glass request", evs.Items)
	}
}

func TestParseAutoApprove(t *testing.T) {
	for _, tt := range []struct {
		value string
		set   bool
		want  []string
		fail  bool
	}{
		{"", false, []string{"ping", "stats"}, false},
		{"", true, nil, false}, // live.autoApprove: [] turns auto-approval off
		{"ping", true, []string{"ping"}, false},
		{"ping, stats", true, []string{"ping", "stats"}, false},
		{"pings", true, nil, true},
		{"stacks", true, nil, true}, // a kind with capabilities always needs an approval
	} {
		got, err := ParseAutoApprove(tt.value, tt.set)
		if (err != nil) != tt.fail || !slices.Equal(got, tt.want) {
			t.Errorf("ParseAutoApprove(%q, %t) = %v, %v; want %v, error %t", tt.value, tt.set, got, err, tt.want, tt.fail)
		}
	}
}

// TestControllerLongMessage: a Job message can have 4096 bytes, and the schema allows 1000
// characters. The controller cuts it, and removes control characters.
func TestControllerLongMessage(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.reconcile(t)
	e.finishJob(t, "r1", "\x1b[2Jnode n1\r\n"+strings.Repeat("é", 3000), false)
	e.reconcile(t)
	r := e.get(t, "r1")
	if n := len([]rune(r.Status.Message)); r.Status.Phase != Failed || n > 1000 || strings.ContainsAny(r.Status.Message, "\x1b\r") {
		t.Errorf("phase %q, message of %d runes %q...; want Failed, at most 1000 runes, no control characters",
			r.Status.Phase, n, r.Status.Message[:min(40, len(r.Status.Message))])
	}
}

// TestBreakGlassEventAtStart: the pod Event comes when the Job starts, and a failed
// create is tried again.
func TestBreakGlassEventAtStart(t *testing.T) {
	glass := func(r *Request) {
		r.Spec.Approval = &Approval{By: "alice", BreakGlass: true, PodUID: "u1"}
		r.Status.PodUID = "u1"
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping", glass))
	failed := false
	e.kube.PrependReactor("create", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !failed {
			failed = true
			return true, nil, errors.New("API server busy")
		}
		return false, nil, nil
	})
	if _, err := e.c.Reconcile(t.Context()); err == nil {
		t.Error("Reconcile hid the failed Event")
	}
	e.reconcile(t)
	evs, _ := e.kube.CoreV1().Events("shop").List(t.Context(), metav1.ListOptions{})
	if len(evs.Items) != 1 || e.get(t, "r1").Status.Phase != Running {
		t.Errorf("%d pod Events, phase %q; want 1 Event while the Job runs", len(evs.Items), e.get(t, "r1").Status.Phase)
	}
}

// TestControllerWakesForPod: no watch sees a pod start, so a request that waits for its
// pod must wake soon.
func TestControllerWakesForPod(t *testing.T) {
	p := pod("web-0", "n1", "u1", true)
	p.Status.Phase = corev1.PodPending
	e := newEnv(t, withPolicy(p), req("r1", "web-0", "ping"))
	if next := e.reconcile(t); next != 10*time.Second {
		t.Errorf("next wake in %v, want 10s", next)
	}
	wantPhase(t, e.get(t, "r1"), Pending, "waiting for the pod to run")
}

// TestProcessStatsFull: stats runs with no capabilities and no approval. With full, it
// waits for an approval, then gets its two capabilities. The Job gets the container ID.
func TestProcessStatsFull(t *testing.T) {
	statsPod := func(name, uid string) *corev1.Pod {
		p := pod(name, "n1", uid, true)
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://" + cid}}
		return p
	}
	full := func(r *Request) { r.Spec.Full = true }
	e := newEnv(t, withPolicy(statsPod("web-0", "u1"), statsPod("web-1", "u2"), statsPod("web-2", "u3")),
		req("plain", "web-0", "stats", func(r *Request) { r.Spec.Seconds = 5 }),
		req("full", "web-1", "stats", full),
		req("approved", "web-2", "stats", full, approvedBy("bob", "u3")))
	e.reconcile(t)
	wantPhase(t, e.get(t, "plain"), Running, "")
	wantPhase(t, e.get(t, "full"), Pending, "approval")
	wantPhase(t, e.get(t, "approved"), Running, "")
	env := func(j *batchv1.Job) map[string]string {
		m := map[string]string{}
		for _, v := range j.Spec.Template.Spec.Containers[0].Env {
			m[v.Name] = v.Value
		}
		return m
	}
	if j := e.jobFor(t, "plain"); j == nil || len(j.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities.Add) != 0 ||
		env(j)["CORECTX_LIVE_CONTAINER_ID"] != cid || env(j)["CORECTX_LIVE_SECONDS"] != "5" ||
		!slices.Equal(j.Spec.Template.Spec.Containers[0].Args, []string{"corectx", "inspect", "stats"}) {
		t.Errorf("stats Job: want no capabilities, the container ID, 5 seconds, and inspect stats: %+v", j)
	}
	if j := e.jobFor(t, "approved"); j == nil || !slices.Equal(j.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities.Add,
		[]corev1.Capability{"DAC_READ_SEARCH", "SYS_PTRACE"}) || env(j)["CORECTX_LIVE_FULL"] != "true" {
		t.Errorf("stats full Job: want DAC_READ_SEARCH and SYS_PTRACE, and full: %+v", j)
	}
}

// TestJobOwner: the controller passes the owner of the pod, through its ReplicaSet, and
// the image digest of the chosen container to the Job, for ResultMeta.
func TestJobOwner(t *testing.T) {
	yes := true
	p := pod("web-7d9f8b6c4-x2xkq", "n1", "u1", true)
	p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-7d9f8b6c4", Controller: &yes}}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://" + cid,
		ImageID: "docker.io/library/web@sha256:5891155db791a361caa77749d09687b1ae2edd24474c6d9ab818ae0038494559"}}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "web-7d9f8b6c4", Namespace: "shop",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", Controller: &yes}}}}
	bare := pod("bare-0", "n1", "u2", true)
	e := newEnv(t, withPolicy(p, rs, bare), req("r1", p.Name, "stats"), req("r2", "bare-0", "ping"))
	e.reconcile(t)
	env := func(name string) map[string]string {
		m := map[string]string{}
		if j := e.jobFor(t, name); j != nil {
			for _, v := range j.Spec.Template.Spec.Containers[0].Env {
				m[v.Name] = v.Value
			}
		}
		return m
	}
	if got := env("r1"); got["CORECTX_LIVE_OWNER_KIND"] != "Deployment" || got["CORECTX_LIVE_OWNER_NAME"] != "web" ||
		got["CORECTX_LIVE_IMAGE_ID"] != p.Status.ContainerStatuses[0].ImageID {
		t.Errorf("stats Job env %v: want the owner Deployment web and the image digest", got)
	}
	if got := env("r2"); got["CORECTX_LIVE_OWNER_KIND"] != "Pod" || got["CORECTX_LIVE_OWNER_NAME"] != "bare-0" {
		t.Errorf("ping Job of a bare pod, env %v: want the owner Pod bare-0", got)
	}
}

// TestControllerRefusesUnclearContainer: a pod with two containers and no choice.
func TestControllerRefusesUnclearContainer(t *testing.T) {
	p := pod("web-0", "n1", "u1", true)
	p.Spec.Containers = []corev1.Container{{Name: "side"}, {Name: "app"}}
	e := newEnv(t, withPolicy(p), req("r1", "web-0", "stats"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "side, app")
}

// TestControllerStatsWaitsForPodToStart: a pod that starts has no container ID yet. A
// stats request must wait, as a ping does, and not get Refused.
func TestControllerStatsWaitsForPodToStart(t *testing.T) {
	p := pod("web-0", "n1", "u1", true)
	p.Status.Phase = corev1.PodPending
	e := newEnv(t, withPolicy(p), req("r1", "web-0", "stats"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Pending, "waiting for the pod to run")
}

// withStacks lets the controller run stacks for one test. L2-3 adds the Job for it.
func withStacks(t *testing.T) {
	old := available
	available = append(slices.Clone(available), "stacks")
	t.Cleanup(func() { available = old })
}

// stackPod is a running pod with one container, and a liveness probe if probe is set.
func stackPod(name, node, uid string, probe *corev1.Probe) *corev1.Pod {
	p := pod(name, node, uid, true)
	p.Spec.Containers[0].LivenessProbe = probe
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://" + cid}}
	return p
}

func TestSnapshotProbeBudget(t *testing.T) {
	withStacks(t)
	exec := corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}
	for _, tt := range []struct {
		name  string
		probe *corev1.Probe
		want  string // phase
		msg   string
	}{
		{"no probe", nil, Running, ""},
		{"defaults: budget 21 s", &corev1.Probe{ProbeHandler: exec}, Running, ""},
		{"failureThreshold 1: budget 1 s", &corev1.Probe{ProbeHandler: exec, FailureThreshold: 1, TimeoutSeconds: 1, PeriodSeconds: 10}, Refused, "liveness budget of 1s"},
		{"budget 5 s", &corev1.Probe{ProbeHandler: exec, FailureThreshold: 2, PeriodSeconds: 4, TimeoutSeconds: 1}, Refused, "liveness budget of 5s"},
		{"budget 10 s", &corev1.Probe{ProbeHandler: exec, FailureThreshold: 2, PeriodSeconds: 9, TimeoutSeconds: 1}, Running, ""},
	} {
		e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", tt.probe)), req("r1", "web-0", "stacks", approvedBy("bob", "u1")))
		e.reconcile(t)
		r := e.get(t, "r1")
		if r.Status.Phase != tt.want || !strings.Contains(r.Status.Message, tt.msg) {
			t.Errorf("%s: phase %q, message %q; want %q with %q", tt.name, r.Status.Phase, r.Status.Message, tt.want, tt.msg)
		}
		if tt.want == Refused && !strings.Contains(r.Status.Message, "live.maxPause of 5s") {
			t.Errorf("%s: message %q, want it to name live.maxPause", tt.name, r.Status.Message)
		}
	}
}

func TestSnapshotCooldown(t *testing.T) {
	withStacks(t)
	finished := func(kind string, ago time.Duration) func(*Request) {
		return func(r *Request) {
			at := metav1.NewTime(now.Add(-ago))
			r.Spec.Kind = kind
			r.Spec.Approval = &Approval{By: "bob", PodUID: "u1"}
			r.Status = Status{Phase: Done, PodUID: "u1", FinishedAt: &at}
		}
	}
	for _, tt := range []struct {
		name string
		prev func(*Request)
		want string
		msg  string
	}{
		{"stacks 20 s ago", finished("stacks", 20*time.Second), Refused, "40s"},
		{"stacks 61 s ago", finished("stacks", 61*time.Second), Running, ""},
		{"stats 5 s ago", finished("stats", 5*time.Second), Running, ""},
		{"refused stacks 5 s ago", func(r *Request) {
			finished("stacks", 5*time.Second)(r)
			r.Status.Phase = Refused // it never ran, so it never stopped the process
		}, Running, ""},
	} {
		e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)),
			req("old", "web-0", "stacks", tt.prev), req("r1", "web-0", "stacks", approvedBy("bob", "u1")))
		e.reconcile(t)
		r := e.get(t, "r1")
		if r.Status.Phase != tt.want || !strings.Contains(r.Status.Message, tt.msg) {
			t.Errorf("%s: phase %q, message %q; want %q with %q", tt.name, r.Status.Phase, r.Status.Message, tt.want, tt.msg)
		}
	}
}

// TestSnapshotProbeOfOtherContainer: only the probe of the chosen container counts.
func TestSnapshotProbeOfOtherContainer(t *testing.T) {
	withStacks(t)
	p := stackPod("web-0", "n1", "u1", nil)
	strict := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}, FailureThreshold: 1, TimeoutSeconds: 1}
	p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "side", LivenessProbe: strict})
	p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: "side", ContainerID: "containerd://" + sandbox})
	e := newEnv(t, withPolicy(p), req("r1", "web-0", "stacks", approvedBy("bob", "u1"), func(r *Request) { r.Spec.Container = "app" }))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Running, "")
}

// TestSnapshotContainerStarting: while the startup probe runs, the liveness probe is off,
// so the budget cannot see the risk. A stopping kind waits for no container that starts.
func TestSnapshotContainerStarting(t *testing.T) {
	withStacks(t)
	p := stackPod("web-0", "n1", "u1", nil)
	no := false
	p.Status.ContainerStatuses[0].Started = &no
	e := newEnv(t, withPolicy(p), req("r1", "web-0", "stacks", approvedBy("bob", "u1")), req("r2", "web-0", "stats"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "the container is still starting")
	wantPhase(t, e.get(t, "r2"), Running, "") // stats never stops the process
}

func TestSnapshotOnePerNode(t *testing.T) {
	withStacks(t)
	statsPod := stackPod("web-3", "n1", "u4", nil)
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil), stackPod("web-1", "n1", "u2", nil), stackPod("web-2", "n2", "u3", nil), statsPod),
		req("a", "web-0", "stacks", approvedBy("bob", "u1")),
		req("b", "web-1", "stacks", approvedBy("bob", "u2")),
		req("c", "web-2", "stacks", approvedBy("bob", "u3")),
		req("d", "web-3", "stats"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "a"), Running, "")
	wantPhase(t, e.get(t, "b"), Pending, "one stopping inspection")
	wantPhase(t, e.get(t, "c"), Running, "") // another node
	wantPhase(t, e.get(t, "d"), Running, "") // stats does not stop the process
	e.finishJob(t, "a", "done", true)
	e.reconcile(t)
	wantPhase(t, e.get(t, "b"), Running, "")
}

// TestSnapshotJobSpec: stacks runs without the test switch, keeps live.maxPause, and
// has a folder with a size limit for the copy of the mapped files.
func TestSnapshotJobSpec(t *testing.T) {
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)), req("r1", "web-0", "stacks", approvedBy("bob", "u1")))
	e.reconcile(t)
	j := e.jobFor(t, "r1")
	if j == nil {
		t.Fatalf("no Job: %+v", e.get(t, "r1").Status)
	}
	ps := j.Spec.Template.Spec
	ct := ps.Containers[0]
	env := map[string]string{}
	for _, v := range ct.Env {
		env[v.Name] = v.Value
	}
	if env["CORECTX_LIVE_MAX_PAUSE"] != "5s" || env["HOME"] != "/tmp" {
		t.Errorf("env %v; want CORECTX_LIVE_MAX_PAUSE 5s and HOME /tmp", env)
	}
	if len(ps.Volumes) != 1 || ps.Volumes[0].EmptyDir == nil || ps.Volumes[0].EmptyDir.SizeLimit == nil ||
		len(ct.VolumeMounts) != 1 || ct.VolumeMounts[0].MountPath != "/tmp" {
		t.Errorf("volumes %+v, mounts %+v; want an emptyDir with a sizeLimit at /tmp", ps.Volumes, ct.VolumeMounts)
	}
	if _, ok := ct.Resources.Limits[corev1.ResourceEphemeralStorage]; !ok {
		t.Errorf("limits %v; want ephemeral-storage", ct.Resources.Limits)
	}
	// With only limits, the requests equal them, and a full node rejects the Job.
	mem, disk := ct.Resources.Requests[corev1.ResourceMemory], ct.Resources.Requests[corev1.ResourceEphemeralStorage]
	if mem.Cmp(resource.MustParse("128Mi")) > 0 || mem.IsZero() || disk.Cmp(resource.MustParse("256Mi")) > 0 || disk.IsZero() {
		t.Errorf("requests %v; want small requests for memory and disk", ct.Resources.Requests)
	}
	if !slices.Equal(ct.Args, []string{"corectx", "inspect", "stacks"}) {
		t.Errorf("args %v", ct.Args)
	}
}

// TestCoreJobScratch: a core Job gets a scratch folder of live.maxCoreSize plus the
// per-file copy limit plus 512 MiB. With the default, that is 3.5 GiB. Other kinds stay
// at 3 GiB (L3 stage B).
func TestCoreJobScratch(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", UID: "u1"},
		Spec: corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "app"}}}}
	for _, maxCore := range []int64{0, 2 << 30, 1 << 30} {
		c := &Controller{Now: time.Now, Namespace: "corectx", Image: "img", MaxCoreSize: maxCore}
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"},
			Spec: Spec{Kind: "core", Pod: "web-0", Requester: "alice", Container: "app"}}
		j := c.job(r, pod, analyse.Owner{})
		ps := j.Spec.Template.Spec
		configured := maxCore
		if configured <= 0 {
			configured = 2 << 30
		}
		want := resource.NewQuantity(configured+DefaultLimits.File+512<<20, resource.BinarySI)
		got := ps.Volumes[0].EmptyDir.SizeLimit
		ephemeral := ps.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage]
		if got == nil || got.Cmp(*want) != 0 || ephemeral.Cmp(*got) != 0 {
			t.Errorf("maxCore %d: volume %v, ephemeral %v; want %s", maxCore, got, ephemeral, want)
		}
		var raw string
		for _, v := range ps.Containers[0].Env {
			if v.Name == "CORECTX_LIVE_MAX_CORE_SIZE" {
				raw = v.Value
			}
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil || q.Value() != configured {
			t.Errorf("maxCore %d: env %q, %v; want %d bytes", maxCore, raw, err, configured)
		}
	}
	c := &Controller{Now: time.Now, Namespace: "corectx", Image: "img", MaxCoreSize: 2 << 30}
	r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"},
		Spec: Spec{Kind: "stacks", Pod: "web-0", Requester: "alice"}}
	j := c.job(r, pod, analyse.Owner{})
	if got := j.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit; got == nil || got.Cmp(scratchSize) != 0 {
		t.Errorf("stacks volume %v; want %s", got, scratchSize.String())
	}
	for _, v := range j.Spec.Template.Spec.Containers[0].Env {
		if v.Name == "CORECTX_LIVE_MAX_CORE_SIZE" {
			t.Errorf("stacks has %s=%s", v.Name, v.Value)
		}
	}
}

// pauseRun runs one core with a memory size, a dump rate, and a liveness budget.
func pauseRun(t *testing.T, memKB, rate int64, budget time.Duration) (string, error) {
	t.Helper()
	return pauseRunSizes(t, memKB, memKB, 0, rate, budget)
}

// pauseRunSizes sets the file length and the resident size apart. The estimate must use
// the resident size plus swap.
func pauseRunSizes(t *testing.T, fileKB, rssKB, swapKB, rate int64, budget time.Duration) (string, error) {
	t.Helper()
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	if fileKB > 0 {
		p.vmSize(7, fileKB)
	}
	p.statusKB(7, "VmRSS", rssKB)
	if swapKB > 0 {
		p.statusKB(7, "VmSwap", swapKB)
	}
	d := &fakeDebugger{}
	o := coreOpts(t, d, "/bin/sh", 1<<20)
	o.DumpRate, o.Budget = rate, budget
	_, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	return d.name, err
}

// TestSnapshotCoreProbeBudget: a pause estimate over half the liveness budget fails
// before the dump. The estimate uses live.dumpRate, and the error names both numbers.
// A different rate changes the result (L3 criteria 4, 11, and 19).
func TestSnapshotCoreProbeBudget(t *testing.T) {
	// The Job refuses when the kill limit of gdb, twice the estimate plus 1 s, is over the
	// budget. At 128 MiB/s and a budget of 4 s, that allows 192 MiB.
	const rate = int64(128 << 20)
	budget := 4 * time.Second
	name, err := pauseRun(t, (192<<20)>>10, rate, budget)
	if err != nil || name != "gdb" {
		t.Errorf("192 MiB: debugger %q, err %v; want the dump. 2 x 1.5 s + 1 s is the budget of 4 s", name, err)
	}
	name, err = pauseRun(t, (200<<20)>>10, rate, budget)
	est := time.Duration(float64(200<<20) / float64(rate) * float64(time.Second))
	if err == nil || name != "" || !strings.Contains(err.Error(), est.String()) || !strings.Contains(err.Error(), budget.String()) ||
		!strings.Contains(err.Error(), "4.125s") || !strings.Contains(err.Error(), "live.dumpRate") ||
		!strings.Contains(err.Error(), "209715200") || !strings.Contains(err.Error(), "134217728") {
		t.Errorf("200 MiB: debugger %q, err %v; want %s, the kill limit 4.125s, and %s, and no dump", name, err, est, budget)
	}
	name, err = pauseRun(t, (200<<20)>>10, rate*4, budget)
	if err != nil || name != "gdb" {
		t.Errorf("200 MiB at 4x rate: debugger %q, err %v; want the dump", name, err)
	}
	name, err = pauseRun(t, (200<<20)>>10, rate, 0)
	if err != nil || name != "gdb" {
		t.Errorf("no budget: debugger %q, err %v; want the dump", name, err)
	}
	name, err = pauseRun(t, 0, rate, budget)
	if err == nil || name != "" || !strings.Contains(err.Error(), "resident size") {
		t.Errorf("no size: debugger %q, err %v; want a missing resident size, and no dump", name, err)
	}
	// An estimate just under half the default budget of 21 s: the old rule allowed it, but
	// gdb could hold the target for 2 x 10.4 s + 1 s, over the budget.
	name, err = pauseRun(t, (1331<<20)>>10, rate, 21*time.Second)
	if err == nil || name != "" || !strings.Contains(err.Error(), "21s") {
		t.Errorf("1331 MiB, budget 21s: debugger %q, err %v; want a refusal, the kill limit is over the budget", name, err)
	}
	name, err = pauseRun(t, (1279<<20)>>10, rate, 21*time.Second)
	if err != nil || name != "gdb" {
		t.Errorf("1279 MiB, budget 21s: debugger %q, err %v; want the dump, 2 x 9.99 s + 1 s is under 21 s", name, err)
	}
	// The estimate uses the resident size, not VmSize. 2000 MiB of VmSize must not be the
	// number in the error.
	name, err = pauseRunSizes(t, (2000<<20)>>10, (200<<20)>>10, 0, rate, budget)
	if err == nil || name != "" || !strings.Contains(err.Error(), "209715200") || strings.Contains(err.Error(), "2097152000") {
		t.Errorf("resident 200 MiB, VmSize 2000 MiB: debugger %q, err %v; want 209715200, not the virtual size", name, err)
	}
	name, err = pauseRunSizes(t, (1<<20)>>10, (100<<20)>>10, (100<<20)>>10, rate, budget)
	if err == nil || name != "" || !strings.Contains(err.Error(), "209715200") {
		t.Errorf("100 MiB resident plus 100 MiB swap: debugger %q, err %v; want 209715200", name, err)
	}

	// The controller has no hostPID, so it does not apply live.maxPause to core. A 1s
	// budget refuses stacks. The same budget lets core run, and the Job gets the rate.
	exec := corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}
	probe := &corev1.Probe{ProbeHandler: exec, FailureThreshold: 1, TimeoutSeconds: 1, PeriodSeconds: 10}
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", probe)), req("r1", "web-0", "core", approvedBy("bob", "u1")))
	e.c.AllowCore, e.c.Live = true, &fakeLive{}
	e.reconcile(t)
	r := e.get(t, "r1")
	if r.Status.Phase != Running || strings.Contains(r.Status.Message, "live.maxPause") {
		t.Fatalf("core: %s %q; want Running, not the maxPause refusal", r.Status.Phase, r.Status.Message)
	}
	env := map[string]string{}
	for _, v := range e.jobFor(t, "r1").Spec.Template.Spec.Containers[0].Env {
		env[v.Name] = v.Value
	}
	q, qerr := resource.ParseQuantity(env["CORECTX_LIVE_DUMP_RATE"])
	if qerr != nil || q.Value() != 128<<20 || env["CORECTX_LIVE_LIVENESS_BUDGET"] != "1s" {
		t.Errorf("env rate %q budget %q; want 128Mi and 1s", env["CORECTX_LIVE_DUMP_RATE"], env["CORECTX_LIVE_LIVENESS_BUDGET"])
	}
	stacks := newEnv(t, withPolicy(stackPod("web-1", "n1", "u2", probe)), req("s1", "web-1", "stacks", approvedBy("bob", "u2")))
	stacks.reconcile(t)
	if stacks.get(t, "s1").Status.Phase != Refused {
		t.Errorf("stacks: %s; want Refused by live.maxPause", stacks.get(t, "s1").Status.Phase)
	}
	sj := (&Controller{Now: time.Now, Namespace: "corectx", Image: "img"}).job(&Request{
		ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "shop", UID: "uid-s1"},
		Spec:       Spec{Kind: "stacks", Pod: "web-1", Requester: "alice"}}, stackPod("web-1", "n1", "u2", nil), analyse.Owner{})
	for _, v := range sj.Spec.Template.Spec.Containers[0].Env {
		if v.Name == "CORECTX_LIVE_DUMP_RATE" {
			t.Errorf("stacks has %s", v.Name)
		}
	}
}

// TestCoreBudgetPickError: a failed container choice must not look like no probe.
// A budget of 0 means no probe, and the Job allows the dump.
func TestCoreBudgetPickError(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", UID: "u1"},
		Spec: corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "app"}, {Name: "sidecar"}}}}
	c := &Controller{Now: time.Now, Namespace: "corectx", Image: "img"}
	r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"},
		Spec: Spec{Kind: "core", Pod: "web-0", Requester: "alice"}}
	j := c.job(r, pod, analyse.Owner{})
	for _, v := range j.Spec.Template.Spec.Containers[0].Env {
		if v.Name == "CORECTX_LIVE_LIVENESS_BUDGET" && v.Value == "0" {
			t.Fatalf("budget %q; a failed container choice must not look like no probe", v.Value)
		}
	}
}

// TestControllerJobKilledWarns: a stopping Job that ended with no message died before it
// could check the target. The request must tell a person that the process may be stopped.
func TestControllerJobKilledWarns(t *testing.T) {
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil), pod("web-1", "n1", "u2", true)),
		req("stacks", "web-0", "stacks", approvedBy("bob", "u1")), req("ping", "web-1", "ping"))
	e.reconcile(t)
	e.finishJob(t, "stacks", "", false)
	e.finishJob(t, "ping", "", false)
	e.reconcile(t)
	wantPhase(t, e.get(t, "stacks"), Failed, "may be stopped")
	wantPhase(t, e.get(t, "stacks"), Failed, "kill -CONT")
	if m := e.get(t, "ping").Status.Message; strings.Contains(m, "may be stopped") {
		t.Errorf("ping never stops a process: %q", m)
	}
}

// TestControllerJobKilledWithLogs: with FallbackToLogsOnError, a Job that SIGKILL ended
// has its last log lines as the message. Exit code 137 still means it never checked.
func TestControllerJobKilledWithLogs(t *testing.T) {
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)), req("r1", "web-0", "stacks", approvedBy("bob", "u1")))
	e.reconcile(t)
	j := e.jobFor(t, "r1")
	j.Status.Failed = 1
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	e.kube.BatchV1().Jobs("corectx").UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	e.kube.CoreV1().Pods("corectx").Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-x", Namespace: "corectx", Labels: map[string]string{batchv1.JobNameLabel: j.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "inspect",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Message: "copy of the mapped files"}}}}},
	}, metav1.CreateOptions{})
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Failed, "may be stopped")
}

// TestProfileJobSpec: profile runs, with PERFMON, and a /tmp for perf.data and the copy.
func TestProfileJobSpec(t *testing.T) {
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)),
		req("r1", "web-0", "profile", approvedBy("bob", "u1"), func(r *Request) { r.Spec.Seconds = 20 }))
	e.reconcile(t)
	j := e.jobFor(t, "r1")
	if j == nil {
		t.Fatalf("no Job: %+v", e.get(t, "r1").Status)
	}
	ps := j.Spec.Template.Spec
	ct := ps.Containers[0]
	if !slices.Equal(ct.Args, []string{"corectx", "inspect", "profile"}) || !slices.Contains(ct.SecurityContext.Capabilities.Add, "PERFMON") {
		t.Errorf("args %v, capabilities %v", ct.Args, ct.SecurityContext.Capabilities.Add)
	}
	if len(ps.Volumes) != 1 || ps.Volumes[0].EmptyDir == nil || len(ct.VolumeMounts) != 1 || ct.VolumeMounts[0].MountPath != "/tmp" {
		t.Errorf("volumes %+v; want an emptyDir at /tmp", ps.Volumes)
	}
	if *j.Spec.ActiveDeadlineSeconds < 20 {
		t.Errorf("deadline %d s, want more than the 20 s of the profile", *j.Spec.ActiveDeadlineSeconds)
	}
}

func TestPing(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"1", "2", "30", "self", "sys", "acpi"} {
		os.Mkdir(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "4"), nil, 0o644) // a file, not a process
	if got, err := Ping("n1", dir); err != nil || got != "node n1, 3 processes" {
		t.Errorf("Ping: %q, %v; want \"node n1, 3 processes\"", got, err)
	}
}

// TestControllerCoreNeedsLiveBucket: only in live-bucket mode does the controller delete a
// core after live.keepCores, so it refuses a core request without a live bucket (L3
// criterion 21). It refuses before an approval, so nobody approves what cannot run.
func TestControllerCoreNeedsLiveBucket(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "core"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "the core kind needs live.bucket, so that the controller deletes the core after live.keepCores")
	if len(e.jobs(t)) != 0 {
		t.Error("a Job for a refused request")
	}
	e = newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "core"))
	e.c.Live = &fakeLive{}
	e.reconcile(t)
	if r := e.get(t, "r1"); strings.Contains(r.Status.Message, "live.bucket") {
		t.Errorf("with a live bucket: %s: %s", r.Status.Phase, r.Status.Message)
	}
}

// TestControllerUnavailableKindBeforeApproval: a kind that this version cannot run is
// refused before the approval step, so nobody approves a request that cannot run. Every
// kind runs now, so the test takes one away.
func TestControllerUnavailableKindBeforeApproval(t *testing.T) {
	old := available
	available = slices.DeleteFunc(slices.Clone(available), func(k string) bool { return k == "profile" })
	t.Cleanup(func() { available = old })
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "profile"))
	e.reconcile(t)
	wantPhase(t, e.get(t, "r1"), Refused, "kind profile is not available in this version")
}

// TestCoreAvailable: with a live bucket and live.allowCore, the controller accepts a
// core request, and waits for a person to approve it (L3 last stage, step 5b).
func TestCoreAvailable(t *testing.T) {
	if !slices.Contains(available, "core") {
		t.Fatalf("available %v; want core", available)
	}
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "core"))
	e.c.Live, e.c.AllowCore = &fakeLive{}, true
	e.reconcile(t)
	if r := e.get(t, "r1"); r.Status.Phase == Refused || len(e.jobs(t)) != 0 {
		t.Errorf("core: %s %q, %d Jobs; want a wait for approval, and no Job yet", r.Status.Phase, r.Status.Message, len(e.jobs(t)))
	}
}

// TestCoreJobCleanUp: a core Job leaves the node 60 s after it ends, not 3600 s. The
// controller deletes a failed core Job at once, because its scratch folder can still
// hold the core (L3 "The core file on the node").
func TestCoreJobCleanUp(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", UID: "u1"},
		Spec: corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "app"}}}}
	for kind, want := range map[string]int32{"core": 60, "stacks": 3600} {
		r := &Request{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "shop", UID: "uid-r1"},
			Spec: Spec{Kind: kind, Pod: "web-0", Requester: "alice", Container: "app"}}
		if ttl := (&Controller{Now: time.Now, Namespace: "corectx", Image: "img"}).job(r, pod, analyse.Owner{}).Spec.TTLSecondsAfterFinished; ttl == nil || *ttl != want {
			t.Errorf("%s: ttlSecondsAfterFinished %d; want %d", kind, *cmp.Or(ttl, new(int32)), want)
		}
	}
	// A delete that the API refuses still leaves the message of the Job in the request.
	e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)), req("r1", "web-0", "core", approvedBy("bob", "u1")))
	e.c.Live, e.c.AllowCore = &fakeLive{}, true
	e.reconcile(t)
	e.finishJob(t, "r1", "gdb: the time limit", false)
	e.kube.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "x", errors.New("no delete"))
	})
	if _, err := e.c.Reconcile(t.Context()); err != nil {
		t.Errorf("reconcile with a refused delete: %v; want no error, the TTL is the backstop", err)
	}
	wantPhase(t, e.get(t, "r1"), Failed, "time limit")
	for kind, deleted := range map[string]bool{"core": true, "stacks": false} {
		e := newEnv(t, withPolicy(stackPod("web-0", "n1", "u1", nil)), req("r1", "web-0", kind, approvedBy("bob", "u1")))
		e.c.Live, e.c.AllowCore = &fakeLive{}, true
		e.reconcile(t)
		e.finishJob(t, "r1", "gdb: the time limit", false)
		e.reconcile(t)
		wantPhase(t, e.get(t, "r1"), Failed, "time limit")
		if gone := e.jobFor(t, "r1") == nil; gone != deleted {
			t.Errorf("%s: the failed Job is gone %v; want %v", kind, gone, deleted)
		}
	}
}

// TestControllerCoreNeedsAllowCore: live.allowCore false means no cores in this cluster,
// also for a request that a person creates with kubectl (issue #73). The controller
// refuses it after the live bucket rule, and before the approval step.
func TestControllerCoreNeedsAllowCore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		live  LiveStore
		allow bool
		want  string
	}{
		{"no live bucket, no allowCore", nil, false, "the core kind needs live.bucket"},
		{"a live bucket, no allowCore", &fakeLive{}, false, "the core kind needs live.allowCore"},
	} {
		e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "core"))
		e.c.Live, e.c.AllowCore = tc.live, tc.allow
		e.reconcile(t)
		if r := e.get(t, "r1"); r.Status.Phase != Refused || !strings.Contains(r.Status.Message, tc.want) {
			t.Errorf("%s: %s %q, want Refused with %q", tc.name, r.Status.Phase, r.Status.Message, tc.want)
		}
	}
	// Another kind does not need allowCore.
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.c.Live = &fakeLive{}
	e.reconcile(t)
	if r := e.get(t, "r1"); strings.Contains(r.Status.Message, "allowCore") {
		t.Errorf("a ping: %s %q", r.Status.Phase, r.Status.Message)
	}
}
