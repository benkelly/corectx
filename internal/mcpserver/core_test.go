package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSnapshotCore: a core result has the files of a crash, so get_thread, get_frame, and
// get_locals work with its live ID, in strict mode (L3 criterion 1).
func TestSnapshotCore(t *testing.T) {
	root := t.TempDir()
	writeCrash(t, root, "live/"+liveID, "demo", uafCrash("apply_fill"))
	meta, _ := json.Marshal(map[string]any{"kind": "core", "namespace": "demo", "pod": "spin", "coreFormat": "extents/1", "coreLength": 1})
	os.WriteFile(filepath.Join(root, "live", liveID, "meta.json"), meta, 0o644)
	gdb, _ := os.ReadFile("testdata/gdb-values.txt")
	var asked string
	o := Options{Events: slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)),
		frameVars: func(_ context.Context, core, _, _, _ string, _ int, _ string) (string, error) {
			asked = core
			return string(gdb), nil
		}}
	cs := connect(t, NewServer(okStore{dirStore(root)}, t.TempDir(), o))
	if got, isErr := call(t, cs, "get_thread", map[string]any{"id": liveID, "thread": "1"}); isErr || !strings.Contains(got, "apply_fill") {
		t.Errorf("get_thread: %s", got)
	}
	for _, tool := range []string{"get_frame", "get_locals"} {
		got, isErr := call(t, cs, tool, map[string]any{"id": liveID, "thread": "1", "frame": 0})
		if isErr || !strings.Contains(got, "frame #0") || strings.Contains(got, `"bob"`) {
			t.Errorf("%s: %s; want the values, in strict mode", tool, got)
		}
	}
	if !strings.HasSuffix(asked, filepath.Join(liveID, "core")) {
		t.Errorf("the debugger read %q; want the cached live core", asked)
	}
}
