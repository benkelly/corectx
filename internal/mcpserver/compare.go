package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
	"github.com/benkelly/corectx/internal/live"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (h *handlers) crashMeta(ctx context.Context, id string) (*baseline.CrashMeta, error) {
	raw, err := h.store.Get(ctx, id, "meta.json")
	if err != nil {
		return nil, fmt.Errorf("crash %s has no meta.json: %w", id, err)
	}
	var m baseline.CrashMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("crash %s: bad meta.json: %w", id, err)
	}
	analyse.CleanStoredNames(m.Names)
	m.HotFunctions = baseline.CleanList(m.HotFunctions)
	m.ThreadRoles = baseline.CleanRoles(m.ThreadRoles)
	return &m, nil
}

// resultMeta reads the meta.json of a crash, or of a stats, stacks, core, or profile result,
// and the stats.json of a stats result. It reads a live result with the read key of the live
// bucket, as get_live does.
func (h *handlers) resultMeta(ctx context.Context, id string) (*baseline.CrashMeta, error) {
	if !live.IDPattern.MatchString(id) {
		return h.crashMeta(ctx, id)
	}
	if h.live == nil {
		return nil, errors.New("live results need live.enabled")
	}
	m, err := baseline.ReadLive(ctx, h.store, id)
	if err != nil {
		return nil, errors.New(clean(err.Error(), 300))
	}
	if !slices.Contains([]string{"stats", "stacks", "core", "profile"}, m.Kind) {
		return nil, fmt.Errorf("compare_baseline takes crash IDs and live results of the kinds stats, stacks, core, and profile. Live result %s is a %s result.", id, clean(m.Kind, 16))
	}
	return m, nil
}

// compareResult compares a crash or a live result with its active baseline, and logs the
// result. It returns nil if no approved baseline matches.
func (h *handlers) compareResult(ctx context.Context, id string, m *baseline.CrashMeta) (*baseline.Comparison, []string, error) {
	if m.Owner == nil || !namespaceName.MatchString(m.Namespace) {
		return nil, []string{"the result has no owner or no namespace in meta.json. An older corectx made it"}, nil
	}
	c, notes, err := h.baselines.CompareResult(ctx, m, h.clock())
	if err != nil {
		return nil, nil, err
	}
	if c == nil {
		return nil, notes, nil
	}
	n := c.Counts()
	// Counts only: a comparison reads no values, and a log line holds no path.
	h.events.Info("baseline compared", "id", id, "baseline", c.Name, "unknown", n["unknown"], "version", n["version"], "config", n["config"])
	return c, notes, nil
}

// withBaseline adds the BASELINE section after the WHERE line of a crash card, at the end
// of a stats card, and at the end of the text block of a stacks, core, or profile card. A
// failed comparison, or a ping result, leaves the card as it is.
func (h *handlers) withBaseline(ctx context.Context, id, card string) string {
	if h.baselines == nil {
		return card
	}
	m, err := h.resultMeta(ctx, id)
	if err != nil {
		return card
	}
	c, _, err := h.compareResult(ctx, id, m)
	if err != nil {
		h.events.Warn("baseline: compare", "id", id, "error", clean(err.Error(), 300))
		return card
	}
	if c == nil {
		return card
	}
	sec := c.Section(h.baselines.Show)
	if before, ok := strings.CutSuffix(card, "\n```\n"); ok && m.Kind != "" {
		return before + "\n" + sec + "```\n"
	}
	if m.Kind != "" {
		return strings.TrimSuffix(card, "\n") + "\n" + sec
	}
	if i := strings.Index(card, "\nWHERE "); i >= 0 {
		end := i + 1 + strings.IndexByte(card[i+1:], '\n') + 1
		if end > i+1 {
			return card[:end] + sec + card[end:]
		}
	}
	return card + "\n```text\n" + sec + "```\n"
}

type compareBaselineArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the crash or the live result"`
	ID        string `json:"id" jsonschema:"crash ID from list_crashes, such as 1796653023-10255, or live ID of a stats, stacks, core, or profile result from list_live"`
}

func (h *handlers) compareBaseline(ctx context.Context, _ *mcp.CallToolRequest, a compareBaselineArgs) (*mcp.CallToolResult, any, error) {
	if !crashID.MatchString(a.ID) && !live.IDPattern.MatchString(a.ID) {
		return nil, nil, fmt.Errorf("bad crash ID or live ID %q: use an ID from list_crashes, or of a stats, stacks, or core result from list_live", a.ID)
	}
	if !namespaceName.MatchString(a.Namespace) {
		return nil, nil, fmt.Errorf("bad namespace %q", a.Namespace)
	}
	m, err := h.resultMeta(ctx, a.ID)
	if err != nil {
		return nil, nil, err
	}
	// A model must not compare a result with the baselines of another namespace.
	if m.Namespace != a.Namespace {
		what := "crash"
		if m.Kind != "" {
			what = "live result"
		}
		return nil, nil, fmt.Errorf("namespace %q differs from the namespace of %s %s", a.Namespace, what, a.ID)
	}
	c, notes, err := h.compareResult(ctx, a.ID, m)
	if err != nil {
		return nil, nil, errors.New(clean(err.Error(), 300))
	}
	if c == nil {
		var b strings.Builder
		owner := "no owner"
		if m.Owner != nil {
			owner = analyse.Clip(m.Owner.Kind) + " " + analyse.Clip(m.Owner.Name)
		}
		fmt.Fprintf(&b, "No approved baseline matches %s, container %s, in namespace %s.\n", owner, analyse.Clip(m.Container), a.Namespace)
		baseline.WriteNotes(&b, notes)
		return text(b.String()), nil, nil
	}
	return text(c.Full(notes)), nil, nil
}
