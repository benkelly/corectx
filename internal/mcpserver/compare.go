package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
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
	return &m, nil
}

// compareCrash compares a crash with its active baseline, and logs the result. It
// returns nil if no approved baseline matches.
func (h *handlers) compareCrash(ctx context.Context, id string, m *baseline.CrashMeta) (*baseline.Comparison, []string, error) {
	if m.Owner == nil || !namespaceName.MatchString(m.Namespace) {
		return nil, []string{"the crash has no owner or no namespace in meta.json. An older corectx captured it"}, nil
	}
	c, notes, err := h.baselines.CompareCrash(ctx, m, h.clock())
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

// withBaseline adds the BASELINE section after the WHERE line of a card. A failed
// comparison leaves the card as it is.
func (h *handlers) withBaseline(ctx context.Context, id, card string) string {
	if h.baselines == nil {
		return card
	}
	m, err := h.crashMeta(ctx, id)
	if err != nil {
		return card
	}
	c, _, err := h.compareCrash(ctx, id, m)
	if err != nil {
		h.events.Warn("baseline: compare", "id", id, "error", clean(err.Error(), 300))
		return card
	}
	if c == nil {
		return card
	}
	sec := c.Section(h.baselines.Show)
	if i := strings.Index(card, "\nWHERE "); i >= 0 {
		end := i + 1 + strings.IndexByte(card[i+1:], '\n') + 1
		if end > i+1 {
			return card[:end] + sec + card[end:]
		}
	}
	return card + "\n```text\n" + sec + "```\n"
}

type compareBaselineArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the crash, from list_crashes"`
	ID        string `json:"id" jsonschema:"crash ID from list_crashes, such as 1796653023-10255"`
}

func (h *handlers) compareBaseline(ctx context.Context, _ *mcp.CallToolRequest, a compareBaselineArgs) (*mcp.CallToolResult, any, error) {
	if err := checkID(a.ID); err != nil {
		return nil, nil, err
	}
	if !namespaceName.MatchString(a.Namespace) {
		return nil, nil, fmt.Errorf("bad namespace %q", a.Namespace)
	}
	m, err := h.crashMeta(ctx, a.ID)
	if err != nil {
		return nil, nil, err
	}
	// A model must not compare a crash with the baselines of another namespace.
	if m.Namespace != a.Namespace {
		return nil, nil, fmt.Errorf("namespace %q differs from the namespace of crash %s", a.Namespace, a.ID)
	}
	c, notes, err := h.compareCrash(ctx, a.ID, m)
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
