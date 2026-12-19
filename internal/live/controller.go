package live

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const (
	policyName   = "corectx-inspectrequest"
	optIn        = "corectx.dev/inspect"
	labelRequest = "corectx.dev/request-uid"
	labelPod     = "corectx.dev/pod-uid"
	labelNode    = "corectx.dev/node"
	labelStops   = "corectx.dev/stops"
	component    = "app.kubernetes.io/component=inspect"
)

// available lists the kinds that this version can run.
var available = []string{"ping", "stats", "stacks", "profile", "core"}

// Controller turns approved InspectRequest objects into Jobs, and writes their status.
type Controller struct {
	Kube              kubernetes.Interface
	Dyn               dynamic.Interface
	Namespace         string // where the Jobs run
	Image             string
	AutoApprove       []string
	RequestTTL        time.Duration
	KeepRequests      time.Duration
	MaxJobsPerNode    int
	MaxJobsPerCluster int
	MaxPause          time.Duration // the time limit of a kind that stops the process
	S3                S3Config
	Live              LiveStore     // the live bucket, with the delete key, or nil
	KeepCores         time.Duration // the controller deletes a live result after this time
	AllowCore         bool          // live.allowCore: false refuses every core request
	Names             bool          // baselines.names: the stacks and core Jobs read names only
	MaxCoreSize       int64         // live.maxCoreSize in bytes. 0 means 2 GiB
	DumpRate          int64         // live.dumpRate in bytes each second. 0 means 128 MiB
	Events            *slog.Logger
	Now               func() time.Time
}

// Reconcile acts once on every request, oldest first. It returns the time until the next
// expiry or clean-up, or 0 if nothing waits.
func (c *Controller) Reconcile(ctx context.Context) (time.Duration, error) {
	list, err := c.Dyn.Resource(Resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	jobs, err := c.Kube.BatchV1().Jobs(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: component})
	if err != nil {
		return 0, err
	}
	var reqs []*Request
	var errs []error
	for _, u := range list.Items {
		r := &Request{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, r); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", u.GetNamespace(), u.GetName(), err))
			continue
		}
		reqs = append(reqs, r)
	}
	slices.SortFunc(reqs, func(a, b *Request) int {
		if d := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); d != 0 {
			return d
		}
		return cmpString(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	var next time.Duration
	for _, r := range reqs {
		wake, err := c.one(ctx, r, &jobs.Items, reqs)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", r.Namespace, r.Name, err))
		}
		if wake > 0 && (next == 0 || wake < next) {
			next = wake
		}
	}
	return next, errors.Join(errs...)
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// one acts on one request. jobs holds the inspection Jobs, and grows when one is created.
func (c *Controller) one(ctx context.Context, r *Request, jobs *[]batchv1.Job, reqs []*Request) (time.Duration, error) {
	now := c.Now()
	if r.DeletionTimestamp != nil {
		return 0, nil
	}
	switch r.Status.Phase {
	case Done, Failed, Refused:
		end := r.CreationTimestamp.Time
		if r.Status.FinishedAt != nil {
			end = r.Status.FinishedAt.Time
		}
		if left := end.Add(c.KeepRequests).Sub(now); left > 0 {
			return left, nil
		}
		err := c.Dyn.Resource(Resource).Namespace(r.Namespace).Delete(ctx, r.Name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			err = nil
		}
		return 0, err
	case Running:
		return 0, c.sync(ctx, r, jobFor(*jobs, r))
	}

	left := r.CreationTimestamp.Add(c.RequestTTL).Sub(now)
	if left <= 0 {
		return 0, c.finish(ctx, r, Refused, "the request expired after "+c.RequestTTL.String())
	}
	if err := r.check(); err != nil {
		return 0, c.finish(ctx, r, Refused, "bad request: "+err.Error())
	}
	if r.Spec.Kind == "core" && c.Live == nil {
		return 0, c.finish(ctx, r, Refused, "the core kind needs live.bucket, so that the controller deletes the core after live.keepCores")
	}
	if r.Spec.Kind == "core" && !c.AllowCore {
		return 0, c.finish(ctx, r, Refused, "the core kind needs live.allowCore, and this cluster has it off")
	}
	// Before the approval, so nobody approves a request that cannot run.
	if !slices.Contains(available, r.Spec.Kind) {
		return 0, c.finish(ctx, r, Refused, "kind "+r.Spec.Kind+" is not available in this version")
	}
	pod, err := c.Kube.CoreV1().Pods(r.Namespace).Get(ctx, r.Spec.Pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, c.finish(ctx, r, Refused, "pod not found")
	}
	if err != nil {
		return left, err
	}
	if pod.Annotations[optIn] != "true" {
		return 0, c.finish(ctx, r, Refused, "pod is not opted in: it needs the annotation "+optIn+": \"true\"")
	}
	uid := string(pod.UID)
	if r.Status.PodUID == "" {
		if err := c.setStatus(ctx, r, func(s *Status) { s.Phase, s.PodUID = Pending, uid }); err != nil {
			return left, err
		}
	}
	if r.Status.PodUID != uid || (r.Spec.Approval != nil && r.Spec.Approval.PodUID != uid) {
		return 0, c.finish(ctx, r, Refused, "pod UID changed: the pod "+r.Spec.Pod+" is not the pod that was requested or approved")
	}
	if r.Spec.Approval == nil && needsApproval(r.Spec, c.AutoApprove) {
		return left, c.pending(ctx, r, fmt.Sprintf("%s: a person with the approver role must approve request %s in namespace %s", WaitingForApproval, r.Name, r.Namespace))
	}
	if j := jobFor(*jobs, r); j != nil {
		return 0, c.started(ctx, r, j)
	}
	if err := c.policyActive(ctx); err != nil {
		return 0, c.finish(ctx, r, Refused, err.Error())
	}
	if pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning {
		// No watch sees the pod start, so wake again soon.
		return min(left, 10*time.Second), c.pending(ctx, r, "waiting for the pod to run")
	}
	// A starting pod has no container ID yet, so the choice comes after the check above.
	if r.Spec.Kind != "ping" {
		name, _, err := PickContainer(pod, r.Spec.Container)
		if err != nil {
			return 0, c.finish(ctx, r, Refused, err.Error())
		}
		if stops(r.Spec.Kind) {
			if starting(pod, name) {
				return 0, c.finish(ctx, r, Refused, "the container is still starting: its liveness probe is off until the startup probe passes, so a pause could restart it. Try again later")
			}
			// NOTE: no hostPID here, so the Job applies the core estimate. Move that refusal here if this process can read the target size.
			if r.Spec.Kind != "core" {
				if budget, ok := livenessBudget(pod, name); ok && 2*c.MaxPause > budget {
					return 0, c.finish(ctx, r, Refused, fmt.Sprintf("live.maxPause of %s is more than half the liveness budget of %s of container %s, so a pause could restart it",
						c.MaxPause, budget, name))
				}
			}
			if wait := cooldown(reqs, r, now); wait > 0 {
				return 0, c.finish(ctx, r, Refused, fmt.Sprintf("the pod had a stopping inspection less than %s ago. Try again in %s", stopCooldown, wait.Round(time.Second)))
			}
		}
	}
	if msg := c.overLimit(*jobs, pod, r); msg != "" {
		return left, c.pending(ctx, r, "waiting: "+msg)
	}
	spec := c.job(r, pod, c.owner(ctx, pod))
	if bad := badCoreBudget(spec); bad != "" {
		return 0, c.finish(ctx, r, Refused, "cannot read the liveness budget of the container: "+bad)
	}
	j, err := c.Kube.BatchV1().Jobs(c.Namespace).Create(ctx, spec, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		j, err = c.Kube.BatchV1().Jobs(c.Namespace).Get(ctx, spec.Name, metav1.GetOptions{})
	}
	if err != nil {
		return left, err
	}
	*jobs = append(*jobs, *j)
	return 0, c.started(ctx, r, j)
}

// started sets Running. For a break-glass request it first adds an Event to the pod, so
// that the pod owner sees the access when it happens. A failed Event stops here, and the
// next reconcile finds the Job and tries again.
func (c *Controller) started(ctx context.Context, r *Request, j *batchv1.Job) error {
	if a := r.Spec.Approval; a != nil && a.BreakGlass {
		msg := fmt.Sprintf("break-glass inspection %s (%s), approved by %s, runs as Job %s", r.Name, r.Spec.Kind, a.By, j.Name)
		if err := c.podEvent(ctx, r, msg); err != nil {
			return err
		}
	}
	return c.setStatus(ctx, r, func(s *Status) { s.Phase, s.JobName, s.ResultID, s.Message = Running, j.Name, ResultID(r), "" })
}

// needsApproval: a kind that needs capabilities always needs an approval, even if an
// operator lists it in autoApprove.
func needsApproval(s Spec, autoApprove []string) bool {
	return len(capabilities(s)) > 0 || !slices.Contains(autoApprove, s.Kind)
}

func jobFor(jobs []batchv1.Job, r *Request) *batchv1.Job {
	for i := range jobs {
		if jobs[i].Labels[labelRequest] == string(r.UID) {
			return &jobs[i]
		}
	}
	return nil
}

func finished(j *batchv1.Job) (batchv1.JobConditionType, bool) {
	for _, c := range j.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return c.Type, true
		}
	}
	return "", false
}

// sync copies the result of a finished Job into the status of its request.
func (c *Controller) sync(ctx context.Context, r *Request, j *batchv1.Job) error {
	if j == nil {
		return c.finish(ctx, r, Failed, "the Job is gone")
	}
	cond, ok := finished(j)
	if !ok {
		return nil
	}
	msg, code := c.terminationMessage(ctx, j)
	if cond == batchv1.JobComplete {
		return c.finish(ctx, r, Done, msg)
	}
	if stops(r.Spec.Kind) && (msg == "" || code == 137) {
		// The Job died before it could check the target, for example by SIGKILL during
		// the attach of dlv. Nothing on the node resumes the process then.
		msg = fmt.Sprintf("the Job ended before it could check the target. The process in pod %s/%s may be stopped: check its state on the node, and resume it with kill -CONT <pid>",
			r.Namespace, r.Spec.Pod)
	}
	if msg == "" {
		msg = "the Job failed"
	}
	if err := c.finish(ctx, r, Failed, msg); err != nil || r.Spec.Kind != "core" {
		return err
	}
	// The scratch folder of a killed Job can still hold the core: delete the Job now. The
	// result is already in the request. If the delete fails, the 60 s TTL is the backstop.
	bg := metav1.DeletePropagationBackground
	if err := c.Kube.BatchV1().Jobs(c.Namespace).Delete(ctx, j.Name, metav1.DeleteOptions{PropagationPolicy: &bg}); err != nil && !apierrors.IsNotFound(err) {
		cmp.Or(c.Events, slog.Default()).Error("live controller: delete a failed core Job", "job", j.Name, "error", err)
	}
	return nil
}

// terminationMessage returns the message and the exit code of the Job's container.
func (c *Controller) terminationMessage(ctx context.Context, j *batchv1.Job) (string, int32) {
	pods, err := c.Kube.CoreV1().Pods(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + j.Name})
	if err != nil {
		return "", 0
	}
	for _, p := range pods.Items {
		for _, s := range p.Status.ContainerStatuses {
			if t := s.State.Terminated; t != nil {
				return t.Message, t.ExitCode
			}
		}
	}
	return "", 0
}

// overLimit returns why a new Job for r on pod must wait, or "".
func (c *Controller) overLimit(jobs []batchv1.Job, pod *corev1.Pod, r *Request) string {
	var forPod, onNode, stopping, total int
	for i := range jobs {
		if _, done := finished(&jobs[i]); done {
			continue
		}
		total++
		if jobs[i].Labels[labelPod] == string(pod.UID) {
			forPod++
		}
		if jobs[i].Labels[labelNode] == nodeKey(pod.Spec.NodeName) {
			onNode++
			if jobs[i].Labels[labelStops] == "true" {
				stopping++
			}
		}
	}
	switch {
	case forPod > 0:
		return "limit of one running Job for each pod"
	case stopping > 0 && stops(r.Spec.Kind):
		return "one stopping inspection on each node at a time"
	case onNode >= c.MaxJobsPerNode:
		return fmt.Sprintf("limit of %d running Jobs for each node", c.MaxJobsPerNode)
	case total >= c.MaxJobsPerCluster:
		return fmt.Sprintf("limit of %d running Jobs in the cluster", c.MaxJobsPerCluster)
	}
	return ""
}

// policyActive returns an error if the admission policy cannot refuse a request. The
// controller trusts the policy for the user names, so it never starts a Job without it.
func (c *Controller) policyActive(ctx context.Context) error {
	adm := c.Kube.AdmissionregistrationV1()
	p, err := adm.ValidatingAdmissionPolicies().Get(ctx, policyName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the admission policy %s is missing: %w", policyName, err)
	}
	if p.Spec.FailurePolicy != nil && *p.Spec.FailurePolicy != admissionv1.Fail {
		return fmt.Errorf("the admission policy %s has failurePolicy %s, not Fail", policyName, *p.Spec.FailurePolicy)
	}
	if len(p.Spec.Validations) == 0 {
		return fmt.Errorf("the admission policy %s has no validations", policyName)
	}
	b, err := adm.ValidatingAdmissionPolicyBindings().Get(ctx, policyName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the binding of the admission policy %s is missing: %w", policyName, err)
	}
	if b.Spec.PolicyName != policyName || !slices.Contains(b.Spec.ValidationActions, admissionv1.Deny) {
		return fmt.Errorf("the binding of the admission policy %s does not deny", policyName)
	}
	if !matchesAll(b.Spec.MatchResources) {
		return fmt.Errorf("the binding of the admission policy %s has matchResources, so it can leave out requests", policyName)
	}
	return nil
}

// matchesAll is true for no matchResources, or for one with empty selectors and rules, as
// the API server can fill in.
func matchesAll(m *admissionv1.MatchResources) bool {
	empty := func(s *metav1.LabelSelector) bool {
		return s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0)
	}
	return m == nil || (empty(m.NamespaceSelector) && empty(m.ObjectSelector) &&
		len(m.ResourceRules) == 0 && len(m.ExcludeResourceRules) == 0)
}

func (c *Controller) pending(ctx context.Context, r *Request, msg string) error {
	if r.Status.Phase == Pending && r.Status.Message == msg {
		return nil
	}
	return c.setStatus(ctx, r, func(s *Status) { s.Phase, s.Message = Pending, msg })
}

// finish sets a final phase, and logs the one "live request" event of the request.
func (c *Controller) finish(ctx context.Context, r *Request, phase, msg string) error {
	at := metav1.NewTime(c.Now())
	if err := c.setStatus(ctx, r, func(s *Status) { s.Phase, s.Message, s.FinishedAt = phase, msg, &at }); err != nil {
		return err
	}
	var approver string
	var breakGlass bool
	if a := r.Spec.Approval; a != nil {
		approver, breakGlass = a.By, a.BreakGlass
	}
	level := slog.LevelInfo
	if breakGlass {
		level = slog.LevelError
	}
	events := c.Events
	if events == nil {
		events = slog.Default()
	}
	events.Log(ctx, level, "live request", "namespace", r.Namespace, "request", r.Name, "requester", r.Spec.Requester,
		"approver", approver, "breakGlass", breakGlass, "pod", r.Spec.Pod, "podUID", r.Status.PodUID, "kind", r.Spec.Kind,
		"reason", r.Spec.Reason, "result", phase, "message", r.Status.Message)
	return nil
}

func (c *Controller) podEvent(ctx context.Context, r *Request, msg string) error {
	t := metav1.NewTime(c.Now())
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: r.Spec.Pod + ".", Namespace: r.Namespace},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: r.Namespace, Name: r.Spec.Pod, UID: types.UID(r.Status.PodUID)},
		Reason:         "CorectxBreakGlass",
		Message:        msg,
		Type:           corev1.EventTypeWarning,
		Source:         corev1.EventSource{Component: "corectx-controller"},
		FirstTimestamp: t,
		LastTimestamp:  t,
		Count:          1,
	}
	_, err := c.Kube.CoreV1().Events(r.Namespace).Create(ctx, ev, metav1.CreateOptions{})
	return err
}

// setStatus changes the status of r, and writes it with the resource version of r, so a
// concurrent change fails instead of being lost.
func (c *Controller) setStatus(ctx context.Context, r *Request, change func(*Status)) error {
	change(&r.Status)
	r.Status.Message = cleanMessage(r.Status.Message)
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
	if err != nil {
		return err
	}
	u, err := c.Dyn.Resource(Resource).Namespace(r.Namespace).UpdateStatus(ctx, &unstructured.Unstructured{Object: obj}, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	r.ResourceVersion = u.GetResourceVersion()
	return nil
}

// Ping returns the node name and the number of processes in procDir.
func Ping(node, procDir string) (string, error) {
	n, err := CountProcesses(procDir)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("node %s, %d processes", node, n), nil
}

// CountProcesses returns the number of process folders in procDir.
func CountProcesses(procDir string) (int, error) {
	es, err := os.ReadDir(procDir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range es {
		if _, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() {
			n++
		}
	}
	return n, nil
}

// Run reconciles at the start, after each change of a request or an inspection Job, and
// when the next request expires or must be deleted. An idle cluster gets no calls. With
// Live, it also deletes old live results, on a timer.
func (c *Controller) Run(ctx context.Context) error {
	if c.Live != nil {
		go c.pruneLoop(ctx)
	}
	for ctx.Err() == nil {
		if err := c.wait(ctx); err != nil {
			slog.Error("live controller", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
	return ctx.Err()
}

// wait starts the watches, reconciles, and returns after the next change or wake time.
// The watches start at the resource version of a fresh list, so old objects do not count
// as changes.
func (c *Controller) wait(ctx context.Context) error {
	reqs, err := c.Dyn.Resource(Resource).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return err
	}
	jobs, err := c.Kube.BatchV1().Jobs(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: component, Limit: 1})
	if err != nil {
		return err
	}
	rw, err := c.Dyn.Resource(Resource).Watch(ctx, metav1.ListOptions{ResourceVersion: reqs.GetResourceVersion()})
	if err != nil {
		return err
	}
	defer rw.Stop()
	jw, err := c.Kube.BatchV1().Jobs(c.Namespace).Watch(ctx, metav1.ListOptions{LabelSelector: component, ResourceVersion: jobs.ResourceVersion})
	if err != nil {
		return err
	}
	defer jw.Stop()
	next, err := c.Reconcile(ctx)
	if err != nil {
		return err
	}
	var timer <-chan time.Time
	if next > 0 {
		timer = time.After(next)
	}
	select {
	case <-ctx.Done():
	case <-rw.ResultChan():
	case <-jw.ResultChan():
	case <-timer:
	}
	return nil
}

// cleanMessage fits a message to the schema: 1000 characters at most, with each control
// character except a newline replaced by a space. Job messages can have 4096 bytes, and
// from L1b they hold text from the target.
func cleanMessage(s string) string {
	r := []rune(strings.Map(func(c rune) rune {
		if c != '\n' && (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)) {
			return ' '
		}
		return c
	}, strings.ToValidUTF8(s, "?")))
	if len(r) > 1000 {
		r = append(r[:999], '…')
	}
	return string(r)
}

// S3Config is where an inspection Job writes its result. Secret names a Secret in the
// namespace of the Jobs, with the keys <KeyPrefix>access-key and <KeyPrefix>secret-key.
// KeyPrefix is "write-" for the live bucket of L3 decision 1.
type S3Config struct {
	Endpoint, Bucket, Secure, Secret, KeyPrefix string
}

// stopCooldown is the time after a stopping inspection before the next one on the pod.
const stopCooldown = 60 * time.Second

// stops is true for the kinds that stop the process while they run.
func stops(kind string) bool { return kind == "stacks" || kind == "core" }

// dumpEstimate is the pause of a core of size bytes at rate bytes each second.
func dumpEstimate(size, rate int64) time.Duration {
	if rate <= 0 || size <= 0 {
		return 0
	}
	return time.Duration(float64(size) / float64(rate) * float64(time.Second))
}

// livenessBudget is the shortest time to a restart when a pause starts just before a
// probe: (failureThreshold - 1) x periodSeconds + timeoutSeconds, with the defaults of
// Kubernetes. A container with no liveness probe has no budget.
func livenessBudget(pod *corev1.Pod, container string) (time.Duration, bool) {
	for _, ct := range pod.Spec.Containers {
		if ct.Name != container || ct.LivenessProbe == nil {
			continue
		}
		p := ct.LivenessProbe
		failures, period, timeout := p.FailureThreshold, p.PeriodSeconds, p.TimeoutSeconds
		if failures == 0 {
			failures = 3
		}
		if period == 0 {
			period = 10
		}
		if timeout == 0 {
			timeout = 1
		}
		return time.Duration((failures-1)*period+timeout) * time.Second, true
	}
	return 0, false
}

// cooldown returns the time left before the pod of r can have another stopping
// inspection. It reads the finished requests, so a restart of the controller keeps it.
func cooldown(reqs []*Request, r *Request, now time.Time) time.Duration {
	var wait time.Duration
	for _, o := range reqs {
		if o == r || o.Status.PodUID != r.Status.PodUID || !stops(o.Spec.Kind) || o.Status.FinishedAt == nil ||
			(o.Status.Phase != Done && o.Status.Phase != Failed) {
			continue
		}
		wait = max(wait, stopCooldown-now.Sub(o.Status.FinishedAt.Time))
	}
	return wait
}

// starting is true while the startup probe of the container runs. The liveness probe is
// off then, so the budget does not show how close a restart is.
func starting(pod *corev1.Pod, container string) bool {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == container && s.Started != nil && !*s.Started {
			return true
		}
	}
	return false
}
