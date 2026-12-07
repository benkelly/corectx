package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// dirStore reads crashes from <root>/<id>/<file>.
type dirStore string

func (d dirStore) IDs(context.Context) ([]string, error) {
	es, err := os.ReadDir(string(d))
	var ids []string
	for _, e := range es {
		ids = append(ids, e.Name())
	}
	return ids, err
}

func (d dirStore) Get(_ context.Context, id, name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(string(d), id, name))
}

func (d dirStore) Fetch(context.Context, string, string) error {
	return errors.New("no cores in tests")
}

func uafCrash(where string) analyse.Crash {
	return analyse.Crash{Runtime: "c", Process: "uaf", Signal: "SIGSEGV", Threads: []analyse.Thread{
		{ID: "1", Crashing: true, Frames: []analyse.Frame{{Index: 0, Func: where, File: "/src/uaf.c", Line: 34}, {Index: 1, Func: "main", File: "/src/uaf.c", Line: 46}}},
		{ID: "4", Frames: []analyse.Frame{{Index: 0, Func: "pause"}, {Index: 1, Func: "idle_worker", File: "/src/uaf.c", Line: 13}}},
		{ID: "5", Frames: []analyse.Frame{{Index: 0, Func: "pause"}, {Index: 1, Func: "idle_worker", File: "/src/uaf.c", Line: 13}}},
	}}
}

func writeCrash(t *testing.T, root, id, ns string, c analyse.Crash) {
	dir := filepath.Join(root, id)
	os.MkdirAll(dir, 0o755)
	b, _ := json.Marshal(c)
	os.WriteFile(filepath.Join(dir, "crash.json"), b, 0o644)
	os.WriteFile(filepath.Join(dir, "card.md"), []byte(c.Card()), 0o644)
	os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"time":"2026-12-07T14:17:03Z","namespace":"`+ns+`","pod":"p-`+id+`"}`), 0o644)
}

func session(t *testing.T) *mcp.ClientSession {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	writeCrash(t, root, "1796653100-10300", "demo", uafCrash("apply_fill"))
	writeCrash(t, root, "1796653200-10400-node-a.example", "other", uafCrash("cancel_all"))

	st, ct := mcp.NewInMemoryTransports()
	if _, err := New(dirStore(root), t.TempDir()).Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.(*mcp.TextContent).Text)
	}
	return b.String(), res.IsError
}

func TestTools(t *testing.T) {
	cs := session(t)
	tests := []struct {
		tool    string
		args    map[string]any
		want    []string
		isError bool
	}{
		{"list_crashes", map[string]any{"namespace": "demo"}, []string{
			"1796653100-10300  2026-12-07T14:17:03Z  demo/p-1796653100-10300  SIGSEGV in uaf (c)\n1796653023-10255"}, false},
		{"list_crashes", map[string]any{"limit": 1}, []string{"1796653200-10400-node-a.example"}, false},
		{"get_card", map[string]any{"id": "1796653023-10255"}, []string{"×2", "idle_worker  [ids: 4 5]"}, false},
		{"get_card", map[string]any{"id": "../etc"}, []string{"bad crash ID"}, true},
		{"get_card", map[string]any{"id": "1-2-../../etc"}, []string{"bad crash ID"}, true},
		{"get_thread", map[string]any{"id": "1796653023-10255", "thread": "1"}, []string{
			"thread 1 crashing\n#0   apply_fill at /src/uaf.c:34\n#1   main at /src/uaf.c:46"}, false},
		{"get_thread", map[string]any{"id": "1796653023-10255", "thread": "9"}, []string{"no thread"}, true},
		{"get_locals", map[string]any{"id": "1796653023-10255", "thread": "1", "frame": 7}, []string{"no frame 7"}, true},
		{"compare_crashes", map[string]any{"a": "1796653023-10255", "b": "1796653100-10300"}, []string{
			"same crash site: true", "only in A (0)"}, false},
		{"compare_crashes", map[string]any{"a": "1796653023-10255", "b": "1796653200-10400-node-a.example"}, []string{
			"same crash site: false", "stacks in both (1):\n  other: pause → idle_worker"}, false},
	}
	for _, tt := range tests {
		got, isErr := call(t, cs, tt.tool, tt.args)
		if isErr != tt.isError {
			t.Errorf("%s %v: isError = %t, output:\n%s", tt.tool, tt.args, isErr, got)
		}
		for _, w := range tt.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s %v: output does not contain %q:\n%s", tt.tool, tt.args, w, got)
			}
		}
	}
}

func TestRedact(t *testing.T) {
	in := "apiKey = 0x1234\n" +
		"  user_password = \"hunter2\"\n" +
		"count = 3\n" +
		"buf = \"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9abcdef\"\n" +
		"long = " + strings.Repeat("ab ", 100)
	want := "apiKey = <redacted>\n" +
		"  user_password = <redacted>\n" +
		"count = 3\n" +
		"buf = \"Bearer <redacted>\"\n" +
		"long = " + strings.Repeat("ab ", 64) + "a…"
	if got := redact(in); got != want {
		t.Errorf("redact:\n%s\nwant:\n%s", got, want)
	}
	if got := redact(strings.Repeat("x = 1\n", 105)); !strings.HasSuffix(got, "x = 1\n… 5 more lines") {
		t.Errorf("long output not cut: ...%s", got[len(got)-30:])
	}
}
