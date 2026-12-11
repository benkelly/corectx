package live

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var coreMeta = ResultMeta{Time: "2026-12-08T12:00:00Z", Namespace: "demo", Pod: "spin", Kind: "core", Node: "n1"}

// coreOpts writes a core of size bytes where gdb is told to, as gcore does.
func coreOpts(t *testing.T, d *fakeDebugger, exe string, size int) SnapshotOptions {
	o := snapshotOpts(d, exe, nil)
	o.Dir = t.TempDir()
	o.Run = func(ctx context.Context, name string, args []string, stdin string) (string, error) {
		for _, a := range args {
			if path, ok := strings.CutPrefix(a, "gcore "); ok && size >= 0 {
				os.WriteFile(path, make([]byte, size), 0o600)
			}
		}
		return d.run(ctx, name, args, stdin)
	}
	return o
}

// TestSnapshotCore: gdb writes the core with gcore, for C and for Go, with the same guards
// as a stack snapshot. The card shows the size and the dump time (L3 criterion 6).
func TestSnapshotCorePause(t *testing.T) {
	goExe, _ := os.Executable() // the test binary is a Go binary
	for _, exe := range []string{"/bin/sh", goExe} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		d := &fakeDebugger{}
		o := coreOpts(t, d, exe, 3<<20)
		copied := ""
		o.Copy = func(_ int, dir string) (string, []Skip, error) { copied = dir; return exe, nil, nil }
		files, summary, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
		if err != nil {
			t.Fatalf("%s: %v", exe, err)
		}
		args := strings.Join(d.args, " ")
		if d.name != "gdb" || !strings.Contains(args, "-iex set auto-load off") || !strings.Contains(args, "-batch") ||
			!slices.Contains(d.args, "gcore "+filepath.Join(o.Dir, "core")) || !strings.HasSuffix(args, "-p 7") {
			t.Errorf("%s: %s %s", exe, d.name, args)
		}
		// The layout of a crash: the core in the folder, the mapped files in root.
		if root := filepath.Join(o.Dir, "root"); copied != root || !slices.Contains(d.args, "set sysroot "+root) {
			t.Errorf("%s: copy to %q, args %s; want the files and the sysroot in %s", exe, copied, args, root)
		}
		card := string(files["card.md"])
		for _, want := range []string{"CORE     core of spin (pid 7)", "POD      demo/spin", "PAUSE    ", "SIZE     3.0 MiB", "WHY      the only process"} {
			if !strings.Contains(card, want) {
				t.Errorf("%s: card has no %q:\n%s", exe, want, card)
			}
		}
		var m ResultMeta
		if json.Unmarshal(files["meta.json"], &m); m.Kind != "core" || m.Summary != summary || !strings.Contains(summary, "3.0 MiB") {
			t.Errorf("%s: meta %+v, summary %q", exe, m, summary)
		}
		if _, ok := files["core"]; ok {
			t.Errorf("%s: the core is in the files map; it stays in o.Dir for a streamed upload", exe)
		}
	}
}

// TestSnapshotCoreTimeout: at the time limit, RunDebugger stops gdb, and the error says
// what the target does now (L3 criterion 7, with the live test).
func TestSnapshotCoreTimeout(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	o := coreOpts(t, &fakeDebugger{}, "/bin/sh", -1)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		return "", fmt.Errorf("gdb: %w", ErrTimeLimit)
	}
	files, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	if err == nil || !strings.Contains(err.Error(), "time limit") || !strings.Contains(err.Error(), "runs on") || files != nil {
		t.Errorf("files %v, err %v; want the time limit, and a target that runs on", files, err)
	}
}

// TestSnapshotCoreNoCore: a gdb that writes no core, or an empty one, is an error.
func TestSnapshotCoreNoCore(t *testing.T) {
	for _, size := range []int{-1, 0} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		_, _, err := Core(t.Context(), p.fs(), cid, "", coreOpts(t, &fakeDebugger{out: "gcore failed"}, "/bin/sh", size), coreMeta)
		if err == nil || !strings.Contains(err.Error(), "no core") {
			t.Errorf("a core of %d bytes: %v; want an error that says no core", size, err)
		}
	}
}

// TestSnapshotCoreSameProcess: the PID must keep its start time after the dump, as for
// a stack snapshot.
func TestSnapshotCoreSameProcess(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{during: func() { p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) }}
	_, _, err := Core(t.Context(), p.fs(), cid, "", coreOpts(t, d, "/bin/sh", 1<<20), coreMeta)
	if err == nil || !strings.Contains(err.Error(), "another start time") {
		t.Errorf("err %v; want another start time", err)
	}
}
