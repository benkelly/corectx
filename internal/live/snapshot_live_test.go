//go:build live && linux

// These tests attach real debuggers to real processes. make e2e-live runs them in a
// privileged container from the corectx image, which has gcc, gdb, and dlv.
package live

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startTarget builds and starts a target, and stops it at the end of the test.
func startTarget(t *testing.T, build ...string) int {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "target")
	cmd := exec.Command(build[0], append(build[1:], "-o", bin)...)
	cmd.Dir = filepath.Dir(build[len(build)-1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command(bin)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	time.Sleep(300 * time.Millisecond)
	return run.Process.Pid
}

// runsOn checks that the target is not stopped by a tracer after the snapshot.
func runsOn(t *testing.T, pid int) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil || (p.State != "R" && p.State != "S") {
		t.Errorf("target %d after the snapshot: state %q, %v; want R or S", pid, p.State, err)
	}
}

func liveSnapshot(t *testing.T, pid int) string {
	t.Helper()
	o := SnapshotOptions{MaxPause: 5 * time.Second, Run: RunDebugger(5 * time.Second), Copy: CopyFiles, Dir: t.TempDir()}
	files, _, err := SnapshotPID(os.DirFS("/proc"), pid, "test", o, ResultMeta{Kind: "stacks"})
	if err != nil {
		t.Fatal(err)
	}
	return string(files["card.md"])
}

func TestLiveSnapshotC(t *testing.T) {
	pid := startTarget(t, "gcc", "-g", "-O0", "/src/testdata/crashers/spin/spin.c")
	card := liveSnapshot(t, pid)
	for _, want := range []string{"SNAPSHOT stacks of target (c)", "hot_inner", "PAUSE"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	runsOn(t, pid)
}

func TestLiveSnapshotGo(t *testing.T) {
	pid := startTarget(t, "go", "build", "/src/testdata/crashers/serve/main.go")
	card := liveSnapshot(t, pid)
	// Full source paths: dlv shortens paths that start with its working folder.
	for _, want := range []string{"SNAPSHOT stacks of target (go)", "main.worker"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	runsOn(t, pid)
}
