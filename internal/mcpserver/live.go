package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/live"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// Live connects the MCP server to the Kubernetes API for the live inspection tools.
type Live struct {
	Dyn       dynamic.Interface
	Requester string        // the user name that the API server sees for this server
	MaxOpen   int           // open requests in one namespace, at most
	Wait      time.Duration // how long a tool waits for a result
	Poll      time.Duration // how often a tool reads the request while it waits
	AllowCore bool          // list snapshot_core: live.allowCore, with a live bucket
}

type pingArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the pod"`
	Pod       string `json:"pod" jsonschema:"name of a pod with the annotation corectx.dev/inspect: \"true\""`
	Reason    string `json:"reason,omitempty" jsonschema:"why you ask, for the approver and the audit log, 500 characters at most"`
}

type liveIDArgs struct {
	ID        string `json:"id" jsonschema:"live result ID from ping_pod or list_live, such as 1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace of the request, from ping_pod. Without it, the server reads the requests of every namespace"`
}

func (h *handlers) addLive(s *mcp.Server, l *Live) {
	h.live = l
	closed, no := false, false
	mcp.AddTool(s, &mcp.Tool{Name: "ping_pod", Title: "Ping a pod",
		Description: "Ask the corectx controller to run a short Job on the node of a pod, and return the node name and its process count. " +
			"This creates an InspectRequest. If it needs an approval, a person must approve it, and you get the request name and a live ID for get_live.",
		Annotations: &mcp.ToolAnnotations{Title: "Ping a pod", ReadOnlyHint: false, DestructiveHint: &no, IdempotentHint: false, OpenWorldHint: &closed}},
		h.pingPod)
	mcp.AddTool(s, &mcp.Tool{Name: "process_stats", Title: "Process statistics",
		Description: "Sample the CPU, memory, threads, states, and context switches of one process in a running container, once each second for 1 to 30 s. " +
			"It reads /proc only, and the process never stops. With full, it also shows open files and I/O, and needs a person to approve. " +
			"This creates an InspectRequest, like ping_pod.",
		Annotations: &mcp.ToolAnnotations{Title: "Process statistics", ReadOnlyHint: false, DestructiveHint: &no, IdempotentHint: false, OpenWorldHint: &closed}},
		h.processStats)
	mcp.AddTool(s, &mcp.Tool{Name: "snapshot_stacks", Title: "Snapshot stacks",
		Description: "Read the stacks of all threads or goroutines of one process in a running container, with gdb or dlv. " +
			"This stops the process for a short time, at most live.maxPause, so a person must approve it. " +
			"It returns a card like a crash card, and get_thread works on its live ID.",
		Annotations: &mcp.ToolAnnotations{Title: "Snapshot stacks", ReadOnlyHint: false, DestructiveHint: &no, IdempotentHint: false, OpenWorldHint: &closed}},
		h.snapshotStacks)
	mcp.AddTool(s, &mcp.Tool{Name: "profile_cpu", Title: "Profile CPU",
		Description: "Sample where one process of a running container spends CPU time, with perf, for 1 to 60 s. " +
			"The process never stops. A person must approve it, because perf can read the process. " +
			"The card shows the top stacks and functions, and the result has profile.folded for flame graph tools.",
		Annotations: &mcp.ToolAnnotations{Title: "Profile CPU", ReadOnlyHint: false, DestructiveHint: &no, IdempotentHint: false, OpenWorldHint: &closed}},
		h.profileCPU)
	if l.AllowCore {
		mcp.AddTool(s, &mcp.Tool{Name: "snapshot_core", Title: "Snapshot core",
			Description: "Write a core of one process in a running container, so that get_frame and get_locals work on its live ID. " +
				"This stops the process for longer than snapshot_stacks, so a person must approve it. " +
				"The core holds the memory of the process, and the controller deletes it after live.keepCores.",
			Annotations: &mcp.ToolAnnotations{Title: "Snapshot core", ReadOnlyHint: false, DestructiveHint: &no, IdempotentHint: false, OpenWorldHint: &closed}},
			h.snapshotCore)
	}
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed}
	mcp.AddTool(s, &mcp.Tool{Name: "get_live", Title: "Get live result",
		Description: "Get the card of one live result, or the state of its request while it waits or runs.", Annotations: read}, h.getLive)
	mcp.AddTool(s, &mcp.Tool{Name: "list_live", Title: "List live results",
		Description: "List live results, newest first: ID, time, pod, kind, and summary.", Annotations: read}, h.listLive)
}

type statsArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the pod"`
	Pod       string `json:"pod" jsonschema:"name of a pod with the annotation corectx.dev/inspect: \"true\""`
	Container string `json:"container,omitempty" jsonschema:"container name. Default: the default-container annotation, or the only container"`
	Process   string `json:"process,omitempty" jsonschema:"process name (comm). Default: the only process, the only child of the oldest process, or the one with the most CPU time"`
	Seconds   int    `json:"seconds,omitempty" jsonschema:"how long to sample, 1 to 30, default 10"`
	Full      bool   `json:"full,omitempty" jsonschema:"also open files and I/O. This needs a person to approve"`
	Reason    string `json:"reason,omitempty" jsonschema:"why you ask, for the approver and the audit log, 500 characters at most"`
}

func (h *handlers) pingPod(ctx context.Context, _ *mcp.CallToolRequest, a pingArgs) (*mcp.CallToolResult, any, error) {
	return h.createRequest(ctx, a.Namespace, live.Spec{Requester: h.live.Requester, Pod: a.Pod, Kind: "ping", Reason: a.Reason})
}

func (h *handlers) processStats(ctx context.Context, _ *mcp.CallToolRequest, a statsArgs) (*mcp.CallToolResult, any, error) {
	if a.Seconds == 0 {
		a.Seconds = 10
	}
	if a.Seconds < 1 || a.Seconds > 30 {
		return nil, nil, fmt.Errorf("seconds is %d; it must be from 1 to 30", a.Seconds)
	}
	return h.createRequest(ctx, a.Namespace, live.Spec{Requester: h.live.Requester, Pod: a.Pod, Kind: "stats",
		Container: a.Container, Process: a.Process, Seconds: a.Seconds, Full: a.Full, Reason: a.Reason})
}

type snapshotArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the pod"`
	Pod       string `json:"pod" jsonschema:"name of a pod with the annotation corectx.dev/inspect: \"true\""`
	Container string `json:"container,omitempty" jsonschema:"container name. Default: the default-container annotation, or the only container"`
	Process   string `json:"process,omitempty" jsonschema:"process name (comm). Default: the only process, the only child of the oldest process, or the one with the most CPU time"`
	Reason    string `json:"reason,omitempty" jsonschema:"why you ask, for the approver and the audit log, 500 characters at most"`
}

func (h *handlers) snapshotStacks(ctx context.Context, _ *mcp.CallToolRequest, a snapshotArgs) (*mcp.CallToolResult, any, error) {
	return h.createRequest(ctx, a.Namespace, live.Spec{Requester: h.live.Requester, Pod: a.Pod, Kind: "stacks",
		Container: a.Container, Process: a.Process, Reason: a.Reason})
}

func (h *handlers) snapshotCore(ctx context.Context, _ *mcp.CallToolRequest, a snapshotArgs) (*mcp.CallToolResult, any, error) {
	return h.createRequest(ctx, a.Namespace, live.Spec{Requester: h.live.Requester, Pod: a.Pod, Kind: "core",
		Container: a.Container, Process: a.Process, Reason: a.Reason})
}

type profileArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the pod"`
	Pod       string `json:"pod" jsonschema:"name of a pod with the annotation corectx.dev/inspect: \"true\""`
	Container string `json:"container,omitempty" jsonschema:"container name. Default: the default-container annotation, or the only container"`
	Process   string `json:"process,omitempty" jsonschema:"process name (comm). Default: the only process, the only child of the oldest process, or the one with the most CPU time"`
	Seconds   int    `json:"seconds,omitempty" jsonschema:"how long to sample, 1 to 60, default 10"`
	Reason    string `json:"reason,omitempty" jsonschema:"why you ask, for the approver and the audit log, 500 characters at most"`
}

func (h *handlers) profileCPU(ctx context.Context, _ *mcp.CallToolRequest, a profileArgs) (*mcp.CallToolResult, any, error) {
	if a.Seconds == 0 {
		a.Seconds = 10
	}
	if a.Seconds < 1 || a.Seconds > 60 {
		return nil, nil, fmt.Errorf("seconds is %d; it must be from 1 to 60", a.Seconds)
	}
	return h.createRequest(ctx, a.Namespace, live.Spec{Requester: h.live.Requester, Pod: a.Pod, Kind: "profile",
		Container: a.Container, Process: a.Process, Seconds: a.Seconds, Reason: a.Reason})
}

// createRequest checks the input and the limit of open requests, creates the request, and
// waits for it.
func (h *handlers) createRequest(ctx context.Context, namespace string, spec live.Spec) (*mcp.CallToolResult, any, error) {
	l := h.live
	if !namespaceName.MatchString(namespace) {
		return nil, nil, fmt.Errorf("bad namespace %q", namespace)
	}
	if err := spec.Validate(); err != nil {
		return nil, nil, err
	}
	res := l.Dyn.Resource(live.Resource).Namespace(namespace)
	list, err := res.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	open := 0
	for _, u := range list.Items {
		phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		if !slices.Contains([]string{live.Done, live.Failed, live.Refused}, phase) {
			open++
		}
	}
	if open >= l.MaxOpen {
		return nil, nil, fmt.Errorf("%d requests are open in namespace %s, the limit is %d. Wait until some finish", open, namespace, l.MaxOpen)
	}
	r := &live.Request{
		TypeMeta:   metav1.TypeMeta{APIVersion: "corectx.dev/v1alpha1", Kind: "InspectRequest"},
		ObjectMeta: metav1.ObjectMeta{Name: spec.Kind + "-" + strings.ToLower(rand.Text()[:8]), Namespace: namespace},
		Spec:       spec,
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
	if err != nil {
		return nil, nil, err
	}
	u, err := res.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
	if err != nil {
		return nil, nil, errors.New(clean(err.Error(), 300))
	}
	created, err := toRequest(u)
	if err != nil {
		return nil, nil, err
	}
	return h.wait(ctx, created)
}

// wait reads the request until it ends, waits for an approval, or l.Wait passes.
func (h *handlers) wait(ctx context.Context, r *live.Request) (*mcp.CallToolResult, any, error) {
	l, id := h.live, live.ResultID(r)
	deadline := time.Now().Add(l.Wait)
	for {
		u, err := l.Dyn.Resource(live.Resource).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return nil, nil, err
		}
		if r, err = toRequest(u); err != nil {
			return nil, nil, err
		}
		switch s := r.Status; {
		case s.Phase == live.Done:
			return h.result(ctx, r, id)
		case s.Phase == live.Failed || s.Phase == live.Refused:
			return nil, nil, fmt.Errorf("request %s in namespace %s: %s: %s", r.Name, r.Namespace, s.Phase, s.Message)
		case s.Phase == live.Pending && strings.HasPrefix(s.Message, live.WaitingForApproval):
			return text(fmt.Sprintf("Request %s in namespace %s waits for approval. A person with the approver role must approve request %s in namespace %s. "+
				"Then call get_live with id %s and namespace %q.", r.Name, r.Namespace, r.Name, r.Namespace, id, r.Namespace)), nil, nil
		}
		if time.Now().After(deadline) {
			return text(fmt.Sprintf("Request %s in namespace %s is not done after %s. Call get_live with id %s and namespace %q later.",
				r.Name, r.Namespace, l.Wait, id, r.Namespace)), nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(l.Poll):
		}
	}
}

// result returns the card of a result in S3.
func (h *handlers) result(ctx context.Context, r *live.Request, id string) (*mcp.CallToolResult, any, error) {
	card, err := h.store.Get(ctx, "live/"+id, "card.md")
	if err != nil {
		return text(fmt.Sprintf("Request %s in namespace %s is done: %s. Its card is not in the store yet. Call get_live with id %s later.",
			r.Name, r.Namespace, clean(r.Status.Message, 200), id)), nil, nil
	}
	return text(string(card)), nil, nil
}

func toRequest(u *unstructured.Unstructured) (*live.Request, error) {
	r := &live.Request{}
	return r, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, r)
}

func checkLiveID(id string) error {
	if !live.IDPattern.MatchString(id) {
		return fmt.Errorf("bad live ID %q: use an ID from ping_pod or list_live", id)
	}
	return nil
}

func (h *handlers) getLive(ctx context.Context, _ *mcp.CallToolRequest, a liveIDArgs) (*mcp.CallToolResult, any, error) {
	if err := checkLiveID(a.ID); err != nil {
		return nil, nil, err
	}
	if a.Namespace != "" && !namespaceName.MatchString(a.Namespace) {
		return nil, nil, fmt.Errorf("bad namespace %q", a.Namespace)
	}
	if card, err := h.store.Get(ctx, "live/"+a.ID, "card.md"); err == nil {
		return text(h.withBaseline(ctx, a.ID, string(card))), nil, nil
	}
	// With a namespace, a user with the requester role in that namespace only can read it.
	list, err := h.live.Dyn.Resource(live.Resource).Namespace(a.Namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) && a.Namespace == "" {
		return nil, nil, fmt.Errorf("%s. If you can read requests in one namespace only, pass the namespace from ping_pod or process_stats", clean(err.Error(), 200))
	}
	if err != nil {
		return nil, nil, err
	}
	for i := range list.Items {
		r, err := toRequest(&list.Items[i])
		if err != nil || live.ResultID(r) != a.ID {
			continue
		}
		phase := r.Status.Phase
		if phase == "" {
			phase = "new"
		}
		return text(fmt.Sprintf("Request %s in namespace %s is %s: %s. The result is not ready.",
			r.Name, r.Namespace, phase, clean(r.Status.Message, 200))), nil, nil
	}
	return nil, nil, errors.New("no live result " + a.ID + ", and no request for it")
}

func (h *handlers) listLive(ctx context.Context, _ *mcp.CallToolRequest, a listArgs) (*mcp.CallToolResult, any, error) {
	limit := a.Limit
	if limit <= 0 {
		limit = 20
	}
	ids, err := h.store.LiveIDs(ctx)
	if err != nil {
		return nil, nil, err
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return checkLiveID(id) != nil })
	slices.Sort(ids)
	slices.Reverse(ids)
	var b strings.Builder
	for _, id := range ids[:min(len(ids), limit, 100)] {
		var m live.ResultMeta
		if raw, err := h.store.Get(ctx, "live/"+id, "meta.json"); err == nil {
			json.Unmarshal(raw, &m)
		}
		fmt.Fprintf(&b, "%s  %s  %s/%s  %s  %s\n", id, clean(m.Time, 64), clean(m.Namespace, 64), clean(m.Pod, 64),
			clean(m.Kind, 16), clean(m.Summary, 120))
	}
	if b.Len() == 0 {
		return text("No live results found."), nil, nil
	}
	return text(b.String()), nil, nil
}

// liveKind returns the error for a crash tool that gets a live ID. Only stacks and cores
// have threads, and later stages add them.
func (h *handlers) liveKind(ctx context.Context, id string) (string, error) {
	var m live.ResultMeta
	raw, err := h.store.Get(ctx, "live/"+id, "meta.json")
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return "", fmt.Errorf("no live result %s", id)
	}
	if m.Kind == "stacks" || m.Kind == "core" {
		return m.Kind, nil // a core result has the files of a crash
	}
	return m.Kind, fmt.Errorf("%s is a live result: a %s result has no stacks", id, clean(m.Kind, 16))
}
