// Package mcpserver serves captured crashes to AI agents over MCP. All tools are read-only.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructions = `corectx serves crash cards for core files captured from Kubernetes pods.
Start with list_crashes, then get_card. Each card line ends with [ids: ...]: thread numbers
for C, goroutine IDs for Go. Pass one of them as "thread" to get_thread. get_thread shows
frame numbers; pass one as "frame" to get_frame or get_locals. Values are redacted and shortened.`

// <unix time>-<pid>, then an optional node name (a DNS name).
var crashID = regexp.MustCompile(`^[0-9]+-[0-9]+(-[a-z0-9][a-z0-9.-]*)?$`)

type handlers struct {
	store Store
	cache string
	mu    sync.Mutex // NOTE: one fetch at a time. Use per-ID locks if many agents share a server.
}

// New returns an MCP server. cache is a folder for downloaded crashes.
// NOTE: the cache is never pruned. Run with a size-limited volume.
func New(store Store, cache string) *mcp.Server {
	h := &handlers{store: store, cache: cache}
	s := mcp.NewServer(&mcp.Implementation{Name: "corectx", Version: "0.3.0"}, &mcp.ServerOptions{Instructions: instructions})
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "list_crashes", Annotations: ro,
		Description: "List captured crashes, newest first: ID, time, pod, and the CRASH line of the card."}, h.listCrashes)
	mcp.AddTool(s, &mcp.Tool{Name: "get_card", Annotations: ro,
		Description: "Get the crash card of one crash: signal, pod, crash site, and threads merged by stack."}, h.getCard)
	mcp.AddTool(s, &mcp.Tool{Name: "get_thread", Annotations: ro,
		Description: "Get every frame of one thread or goroutine, with frame numbers, functions, and source lines."}, h.getThread)
	mcp.AddTool(s, &mcp.Tool{Name: "get_frame", Annotations: ro,
		Description: "Get the function, source line, and argument values of one frame. Runs the debugger, so the first call on a crash is slow."}, h.getFrame)
	mcp.AddTool(s, &mcp.Tool{Name: "get_locals", Annotations: ro,
		Description: "Get the local variable values of one frame. Runs the debugger, so the first call on a crash is slow."}, h.getLocals)
	mcp.AddTool(s, &mcp.Tool{Name: "compare_crashes", Annotations: ro,
		Description: "Compare two crashes: same crash site or not, and which thread stacks they share."}, h.compareCrashes)
	return s
}

type listArgs struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"only crashes from this Kubernetes namespace"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum number of crashes, default 20"`
}

type idArgs struct {
	ID string `json:"id" jsonschema:"crash ID from list_crashes, such as 1796653023-10255"`
}

type threadArgs struct {
	ID     string `json:"id" jsonschema:"crash ID from list_crashes"`
	Thread string `json:"thread" jsonschema:"thread number (C) or goroutine ID (Go), from the [ids: ...] of a card line"`
}

type frameArgs struct {
	ID     string `json:"id" jsonschema:"crash ID from list_crashes"`
	Thread string `json:"thread" jsonschema:"thread number (C) or goroutine ID (Go)"`
	Frame  int    `json:"frame" jsonschema:"frame number from get_thread, 0 is the innermost frame"`
}

type compareArgs struct {
	A string `json:"a" jsonschema:"first crash ID"`
	B string `json:"b" jsonschema:"second crash ID"`
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func checkID(id string) error {
	if !crashID.MatchString(id) {
		return fmt.Errorf("bad crash ID %q: use an ID from list_crashes", id)
	}
	return nil
}

func (h *handlers) listCrashes(ctx context.Context, _ *mcp.CallToolRequest, a listArgs) (*mcp.CallToolResult, any, error) {
	if a.Limit <= 0 {
		a.Limit = 20
	}
	ids, err := h.store.IDs(ctx)
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	var b strings.Builder
	n := 0
	for _, id := range ids {
		if n == a.Limit {
			break
		}
		var m struct {
			Time      string `json:"time"`
			Namespace string `json:"namespace"`
			Pod       string `json:"pod"`
		}
		if raw, err := h.store.Get(ctx, id, "meta.json"); err == nil {
			json.Unmarshal(raw, &m)
		}
		if a.Namespace != "" && m.Namespace != a.Namespace {
			continue
		}
		line := "no card"
		if card, err := h.store.Get(ctx, id, "card.md"); err == nil {
			for l := range strings.Lines(string(card)) {
				if rest, ok := strings.CutPrefix(l, "CRASH"); ok {
					line = strings.TrimSpace(rest)
					break
				}
			}
		}
		fmt.Fprintf(&b, "%s  %s  %s/%s  %s\n", id, m.Time, m.Namespace, m.Pod, line)
		n++
	}
	if n == 0 {
		return text("No crashes found."), nil, nil
	}
	return text(b.String()), nil, nil
}

func (h *handlers) getCard(ctx context.Context, _ *mcp.CallToolRequest, a idArgs) (*mcp.CallToolResult, any, error) {
	if err := checkID(a.ID); err != nil {
		return nil, nil, err
	}
	card, err := h.store.Get(ctx, a.ID, "card.md")
	if err != nil {
		return nil, nil, err
	}
	return text(string(card)), nil, nil
}

func (h *handlers) crash(ctx context.Context, id string) (*analyse.Crash, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	raw, err := h.store.Get(ctx, id, "crash.json")
	if err != nil {
		return nil, fmt.Errorf("crash %s has no crash.json (analysis failed, or captured before M3): %w", id, err)
	}
	var c analyse.Crash
	return &c, json.Unmarshal(raw, &c)
}

func findThread(c *analyse.Crash, id string) (*analyse.Thread, error) {
	for i := range c.Threads {
		if c.Threads[i].ID == id {
			return &c.Threads[i], nil
		}
	}
	return nil, fmt.Errorf("no thread %q in this crash: use an ID from [ids: ...] on the card", id)
}

func (h *handlers) getThread(ctx context.Context, _ *mcp.CallToolRequest, a threadArgs) (*mcp.CallToolResult, any, error) {
	c, err := h.crash(ctx, a.ID)
	if err != nil {
		return nil, nil, err
	}
	t, err := findThread(c, a.Thread)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "thread %s", t.ID)
	if t.State != "" {
		fmt.Fprintf(&b, " [%s]", t.State)
	}
	if t.Crashing {
		b.WriteString(" crashing")
	}
	b.WriteString("\n")
	for _, f := range t.Frames {
		fmt.Fprintf(&b, "#%-3d %s", f.Index, f.Func)
		if f.File != "" {
			fmt.Fprintf(&b, " at %s:%d", f.File, f.Line)
		}
		b.WriteString("\n")
	}
	return text(b.String()), nil, nil
}

// fetch downloads a crash to the cache once and returns its folder.
func (h *handlers) fetch(ctx context.Context, id string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir := filepath.Join(h.cache, id)
	if _, err := os.Stat(filepath.Join(dir, "core")); err == nil {
		return dir, nil
	}
	tmp := dir + ".tmp"
	os.RemoveAll(tmp)
	if err := h.store.Fetch(ctx, id, tmp); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(tmp, "core")); err != nil {
		return "", errors.New("crash " + id + " has no core file")
	}
	return dir, os.Rename(tmp, dir)
}

func (h *handlers) vars(ctx context.Context, a frameArgs, what string) (string, error) {
	c, err := h.crash(ctx, a.ID)
	if err != nil {
		return "", err
	}
	t, err := findThread(c, a.Thread)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(t.Frames, func(f analyse.Frame) bool { return f.Index == a.Frame })
	if i < 0 {
		return "", fmt.Errorf("no frame %d in thread %s: use a frame number from get_thread", a.Frame, a.Thread)
	}
	dir, err := h.fetch(ctx, a.ID)
	if err != nil {
		return "", err
	}
	out, err := analyse.FrameVars(ctx, filepath.Join(dir, "core"), filepath.Join(dir, "binary"),
		filepath.Join(dir, "root"), a.Thread, a.Frame, what)
	if err != nil {
		return "", err
	}
	f := t.Frames[i]
	head := fmt.Sprintf("frame #%d %s", f.Index, f.Func)
	if f.File != "" {
		head += fmt.Sprintf(" at %s:%d", f.File, f.Line)
	}
	return head + "\n" + what + ":\n" + redact(out), nil
}

func (h *handlers) getFrame(ctx context.Context, _ *mcp.CallToolRequest, a frameArgs) (*mcp.CallToolResult, any, error) {
	out, err := h.vars(ctx, a, "args")
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

func (h *handlers) getLocals(ctx context.Context, _ *mcp.CallToolRequest, a frameArgs) (*mcp.CallToolResult, any, error) {
	out, err := h.vars(ctx, a, "locals")
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

func (h *handlers) compareCrashes(ctx context.Context, _ *mcp.CallToolRequest, a compareArgs) (*mcp.CallToolResult, any, error) {
	ca, err := h.crash(ctx, a.A)
	if err != nil {
		return nil, nil, err
	}
	cb, err := h.crash(ctx, a.B)
	if err != nil {
		return nil, nil, err
	}
	return text(compare(a.A, ca, a.B, cb)), nil, nil
}

func compare(idA string, a *analyse.Crash, idB string, b *analyse.Crash) string {
	stacks := func(c *analyse.Crash) []string {
		var s []string
		for _, g := range c.Groups() {
			s = append(s, g.Role+": "+g.Stack)
		}
		return s
	}
	sa, sb := stacks(a), stacks(b)
	var both, onlyA, onlyB []string
	for _, s := range sa {
		if slices.Contains(sb, s) {
			both = append(both, s)
		} else {
			onlyA = append(onlyA, s)
		}
	}
	for _, s := range sb {
		if !slices.Contains(sa, s) {
			onlyB = append(onlyB, s)
		}
	}
	same := a.Signal == b.Signal && a.Process == b.Process && a.Where() == b.Where()

	var out strings.Builder
	fmt.Fprintf(&out, "A %s: %s in %s at %s\n", idA, a.Signal, a.Process, a.Where())
	fmt.Fprintf(&out, "B %s: %s in %s at %s\n", idB, b.Signal, b.Process, b.Where())
	fmt.Fprintf(&out, "same crash site: %t\n", same)
	for _, part := range []struct {
		name   string
		stacks []string
	}{{"stacks in both", both}, {"only in A", onlyA}, {"only in B", onlyB}} {
		fmt.Fprintf(&out, "%s (%d):\n", part.name, len(part.stacks))
		for _, s := range part.stacks {
			fmt.Fprintf(&out, "  %s\n", s)
		}
	}
	return out.String()
}
