package mcpserver

import (
	"bytes"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
	"github.com/benkelly/corectx/internal/capture"
)

// TestNamesHoldNoValues: BL7 criterion 3. No value reaches meta.json, the card, the
// tool, or a log. The fixture has AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE.
func TestNamesHoldNoValues(t *testing.T) {
	capture.CollectNames = true
	t.Cleanup(func() { capture.CollectNames = false })
	proc := t.TempDir()
	d := filepath.Join(proc, "42")
	os.MkdirAll(filepath.Join(d, "fd"), 0o755)
	os.WriteFile(filepath.Join(d, "status"), []byte("Threads:\t1\nVmRSS:\t4 kB\n"), 0o644)
	os.WriteFile(filepath.Join(d, "cmdline"), []byte("/bin/app\x00--db-url=postgres://user:secret@db/app\x00-pMyPass=word\x00"), 0o644)
	os.WriteFile(filepath.Join(d, "environ"), []byte("AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\x00"), 0o644)
	base := t.TempDir()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	if err := capture.Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "spool", "1796648520-42")
	var texts []string
	filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() == "core" || e.Name() == "binary" {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		texts = append(texts, string(b))
		return nil
	})
	all := strings.Join(texts, "\n") + logs.String()
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "--db-url", "-p"} {
		if !strings.Contains(all, name) {
			t.Errorf("the spool has no name %q:\n%s", name, all)
		}
	}
	values := []string{"AKIAIOSFODNN7EXAMPLE", "postgres://", "MyPass"}
	for _, v := range values {
		if strings.Contains(all, v) {
			t.Errorf("a value %q is in the spool or the log", v)
		}
	}

	c := baseCrash()
	c.Names = &analyse.ProcNames{Env: []string{"AWS_ACCESS_KEY_ID"}, Args: []string{"--db-url", "-p"}}
	// A leaked value in the crash meta must not reach the card or the tool.
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "AKIAIOSFODNN7EXAMPLE") {
		c.Names.Env = append(c.Names.Env, "AKIAIOSFODNN7EXAMPLE")
	}
	root := blRoot(t, c)
	var events bytes.Buffer
	o := Options{Events: slog.New(slog.NewTextHandler(&events, nil)),
		Baselines: &baseline.Baselines{Names: true,
			Compare: []string{"build", "mapped", "threads", "rss", "files", "names"},
			Show:    []string{"config", "version", "unknown"}, KeepReplaced: 168 * time.Hour,
			Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	b := baseBaseline()
	b.Names = map[string]any{"env": []any{"PATH"}, "args": []any{}}
	cs := blSession(t, root, o, b.obj())
	card, tool := cardOut(t, cs), compareOut(t, cs)
	shown := card + tool + events.String()
	if !strings.Contains(shown, "AWS_ACCESS_KEY_ID") {
		t.Errorf("the card and the tool do not show the name:\n%s", shown)
	}
	for _, v := range values {
		if strings.Contains(shown, v) {
			t.Errorf("a value %q is on the card, in the tool, or in a log", v)
		}
	}
}
