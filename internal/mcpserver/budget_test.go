package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const smallBudget = 600

var cutNote = regexp.MustCompile(`… (\d+) of (\d+) characters not shown \(result limit (\d+)\)\.(.*)$`)

// bigCrash has n threads with different stacks, so its card has n lines.
func bigCrash(n int) analyse.Crash {
	c := uafCrash("apply_fill")
	for i := range n {
		c.Threads = append(c.Threads, analyse.Thread{ID: strconv.Itoa(100 + i), Frames: []analyse.Frame{
			{Index: 0, Func: "pause"}, {Index: 1, Func: fmt.Sprintf("worker_%03d", i), File: "/src/uaf.c", Line: 13}}})
	}
	return c
}

// bigStore holds 60 crashes, a card of many lines, a deep stack, and 40 live results.
func bigStore(t *testing.T) string {
	root := t.TempDir()
	for i := range 60 {
		writeCrash(t, root, fmt.Sprintf("17966530%02d-10255", i), "demo", uafCrash("apply_fill"))
	}
	writeCrash(t, root, "1796653100-10300", "demo", bigCrash(40))
	writeCrash(t, root, "1796653101-10301", "demo", bigCrash(41))
	deep := analyse.Crash{Runtime: "c", Process: "deep", Signal: "SIGSEGV", Threads: []analyse.Thread{{ID: "1", Crashing: true}}}
	for i := range 5000 {
		deep.Threads[0].Frames = append(deep.Threads[0].Frames, analyse.Frame{Index: i, Func: "recurse"})
	}
	writeCrash(t, root, "1796653000-10100", "deep", deep)
	for i := range 40 {
		writeLive(t, root, fmt.Sprintf("17967310%02d-%s", i, liveUID), "ping", "node n1, 40 processes")
	}
	big := bigCrash(40)
	os.WriteFile(filepath.Join(root, "live", "1796731000-"+liveUID, "card.md"), []byte(big.Card()), 0o644)
	return root
}

// budgetEnv serves bigStore with the live tools and the budget max (0 for the default).
func budgetEnv(t *testing.T, max int) *mcp.ClientSession {
	var lines []string
	for i := range 100 {
		lines = append(lines, fmt.Sprintf("password = hunter2-%03d", i))
	}
	o := Options{MaxResult: max, Live: &Live{Requester: "alice", MaxOpen: 20, Wait: 20 * time.Millisecond, Poll: 5 * time.Millisecond, AllowCore: true},
		frameVars: func(context.Context, string, string, string, string, int, string) (string, error) {
			return strings.Join(lines, "\n"), nil
		}}
	cs, _ := liveEnvWith(t, okStore{dirStore(bigStore(t))}, o)
	return cs
}

var budgetArgs = map[string]map[string]any{
	"list_crashes":    {"limit": 100},
	"get_card":        {"id": "1796653100-10300"},
	"get_thread":      {"id": "1796653000-10100", "thread": "1"},
	"get_frame":       {"id": "1796653100-10300", "thread": "1", "frame": 0},
	"get_locals":      {"id": "1796653100-10300", "thread": "1", "frame": 0},
	"compare_crashes": {"a": "1796653100-10300", "b": "1796653101-10301"},
	"ping_pod":        {"namespace": "shop", "pod": "web-0", "reason": strings.Repeat("r", 500)},
	"process_stats":   {"namespace": "shop", "pod": "web-0"},
	"snapshot_stacks": {"namespace": "shop", "pod": "web-0"},
	"snapshot_core":   {"namespace": "shop", "pod": "web-0"},
	"profile_cpu":     {"namespace": "shop", "pod": "web-0"},
	"get_live":        {"id": "1796731000-" + liveUID},
	"list_live":       {"limit": 100},
}

func TestResultBudget(t *testing.T) {
	cs := budgetEnv(t, smallBudget)
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		args, ok := budgetArgs[tool.Name]
		if !ok {
			t.Errorf("%s: no arguments in budgetArgs", tool.Name)
			continue
		}
		got, _ := call(t, cs, tool.Name, args)
		if n := utf8.RuneCountInString(got); n > smallBudget {
			t.Errorf("%s: %d characters, over the budget of %d:\n%s", tool.Name, n, smallBudget, got)
		}
	}
	if len(tools.Tools) != len(budgetArgs) {
		t.Errorf("%d tools, %d in budgetArgs", len(tools.Tools), len(budgetArgs))
	}
}

func TestResultBudgetNote(t *testing.T) {
	small, full := budgetEnv(t, smallBudget), budgetEnv(t, 0)
	for _, tc := range []struct{ tool, hint string }{
		{"list_crashes", " Pass a smaller limit, or a namespace."},
		{"list_live", " Pass a smaller limit."},
		{"get_card", " For one stack, call get_thread with an ID from [ids: ...]."},
		{"get_live", " For one stack, call get_thread with an ID from [ids: ...]."},
		{"get_thread", ""},
		{"get_locals", ""},
	} {
		whole, _ := call(t, full, tc.tool, budgetArgs[tc.tool])
		got, _ := call(t, small, tc.tool, budgetArgs[tc.tool])
		m := cutNote.FindStringSubmatchIndex(got)
		if m == nil {
			t.Errorf("%s: no cut note:\n%s", tc.tool, got)
			continue
		}
		body := got[:m[0]]
		if !strings.HasSuffix(body, "\n") {
			t.Errorf("%s: the note does not start a line:\n%s", tc.tool, got)
		}
		if !strings.HasPrefix(whole, body) {
			body = strings.TrimSuffix(body, "```\n") // the added closing fence is not a part of the result
		}
		cut, _ := strconv.Atoi(got[m[2]:m[3]])
		total, _ := strconv.Atoi(got[m[4]:m[5]])
		if limit := got[m[6]:m[7]]; limit != strconv.Itoa(smallBudget) {
			t.Errorf("%s: limit %s, want %d", tc.tool, limit, smallBudget)
		}
		if hint := got[m[8]:m[9]]; hint != tc.hint {
			t.Errorf("%s: hint %q, want %q", tc.tool, hint, tc.hint)
		}
		if total != utf8.RuneCountInString(whole) || cut != total-utf8.RuneCountInString(body) || !strings.HasPrefix(whole, body) {
			t.Errorf("%s: %d of %d cut, but the whole result has %d characters and %d are shown",
				tc.tool, cut, total, utf8.RuneCountInString(whole), utf8.RuneCountInString(body))
		}
	}
	if got, _ := call(t, small, "get_card", map[string]any{"id": "1796653023-10255"}); strings.Contains(got, "not shown") {
		t.Errorf("a result under the budget is cut:\n%s", got)
	}
}

func TestResourceBudget(t *testing.T) {
	small, full := budgetEnv(t, smallBudget), budgetEnv(t, 0)
	for _, tc := range []struct{ uri, hint string }{
		{"corectx://crashes", " Call list_crashes with a limit or a namespace."},
		{"corectx://crash/1796653100-10300/card", " For one stack, call get_thread with an ID from [ids: ...]."},
	} {
		res, err := small.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: tc.uri})
		if err != nil {
			t.Fatal(err)
		}
		got := res.Contents[0].Text
		if n := utf8.RuneCountInString(got); n > smallBudget {
			t.Errorf("%s: %d characters, over the budget of %d", tc.uri, n, smallBudget)
		}
		whole, _ := full.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: tc.uri})
		if utf8.RuneCountInString(whole.Contents[0].Text) <= smallBudget {
			continue // the 20 newest crashes can fit
		}
		if m := cutNote.FindStringSubmatch(got); m == nil || m[4] != tc.hint {
			t.Errorf("%s: no cut note with hint %q:\n%s", tc.uri, tc.hint, got)
		}
	}
}

func TestResultBudgetLines(t *testing.T) {
	cs := budgetEnv(t, smallBudget)
	got, _ := call(t, cs, "get_locals", budgetArgs["get_locals"])
	m := cutNote.FindStringIndex(got)
	if m == nil {
		t.Fatalf("no cut note:\n%s", got)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got[:m[0]], "\n"), "\n") {
		if strings.Contains(line, "password") && line != "password = <redacted>" {
			t.Errorf("a cut line, or a cut redaction: %q", line)
		}
	}
	// A line of multi-byte characters counts as characters, and a line over the budget is dropped.
	for _, tc := range []struct {
		in   string
		kept string
	}{
		{strings.Repeat("é", 300) + "\n" + strings.Repeat("é", 300) + "\n", strings.Repeat("é", 300) + "\n"},
		{strings.Repeat("x", 700) + "\nshort\n", ""},
	} {
		out := budget(tc.in, smallBudget, "")
		m := cutNote.FindStringIndex(out)
		if n := utf8.RuneCountInString(out); n > smallBudget || m == nil || out[:m[0]] != tc.kept {
			t.Errorf("budget(%.20q…): %d characters:\n%s", tc.in, n, out)
		}
		if strings.Count(out, "é") != strings.Count(tc.kept, "é") || strings.Contains(out, "x") {
			t.Errorf("budget(%.20q…) kept a part of a line:\n%s", tc.in, out)
		}
	}
}

func TestResultBudgetFence(t *testing.T) {
	fenced := func(in, after int) string {
		var b strings.Builder
		b.WriteString("# card\n\n```text\n")
		for i := range in {
			fmt.Fprintf(&b, "frame %03d\n", i)
		}
		b.WriteString("```\n")
		for i := range after {
			fmt.Fprintf(&b, "note %03d\n", i)
		}
		return b.String()
	}
	for _, tc := range []struct {
		name  string
		in    string
		fence bool
	}{
		{"cut in the block", fenced(100, 0), true},
		{"cut after the block", fenced(2, 100), false},
	} {
		out := budget(tc.in, smallBudget, "")
		m := cutNote.FindStringSubmatchIndex(out)
		if m == nil {
			t.Fatalf("%s: no cut note:\n%s", tc.name, out)
		}
		body := out[:m[0]]
		shown := body
		if tc.fence {
			if !strings.HasSuffix(body, "\n```\n") {
				t.Errorf("%s: no closing fence before the note:\n%s", tc.name, out)
			}
			shown = strings.TrimSuffix(body, "```\n")
		}
		if !strings.HasPrefix(tc.in, shown) {
			t.Errorf("%s: an added or a changed line:\n%s", tc.name, out)
		}
		cut, _ := strconv.Atoi(out[m[2]:m[3]])
		if cut != utf8.RuneCountInString(tc.in)-utf8.RuneCountInString(shown) {
			t.Errorf("%s: %d cut, but %d of %d are shown", tc.name, cut, utf8.RuneCountInString(shown), utf8.RuneCountInString(tc.in))
		}
	}
	// Each budget that cuts keeps whole lines, closes the block, and fits the fence line in max.
	in := fenced(100, 100)
	for max := 60; max < utf8.RuneCountInString(in); max++ {
		out := budget(in, max, "")
		m := cutNote.FindStringIndex(out)
		if n := utf8.RuneCountInString(out); n > max || m == nil {
			t.Fatalf("max %d: %d characters:\n%s", max, n, out)
		}
		body := out[:m[0]]
		if strings.Count(body, "```")%2 != 0 {
			t.Fatalf("max %d: an open fence:\n%s", max, out)
		}
		if !strings.HasPrefix(in, body) && !strings.HasPrefix(in, strings.TrimSuffix(body, "```\n")) {
			t.Fatalf("max %d: not a prefix of the input:\n%s", max, out)
		}
	}
}
