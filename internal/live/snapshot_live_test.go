//go:build live && linux

// These tests attach real debuggers to real processes. make e2e-live runs them in a
// privileged container from the corectx image, which has gcc, gdb, and dlv.
package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startTarget builds and starts a target, and stops it at the end of the test.
func startTarget(t *testing.T, build ...string) int {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "target")
	// -o goes before the source, as go build wants it.
	src := build[len(build)-1]
	cmd := exec.Command(build[0], append(append(slices.Clone(build[1:len(build)-1]), "-o", bin), src)...)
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

func liveSnapshot(t *testing.T, pid int) (card, crash string) {
	t.Helper()
	o := SnapshotOptions{MaxPause: 5 * time.Second, Run: RunDebugger(5 * time.Second), Copy: CopyFiles, Dir: t.TempDir()}
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := SnapshotPID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "stacks"})
	if err != nil {
		t.Fatal(err)
	}
	return string(files["card.md"]), string(files["crash.json"])
}

func TestLiveSnapshotC(t *testing.T) {
	pid := startTarget(t, "gcc", "-g", "-O0", "/src/testdata/crashers/spin/spin.c")
	card, crash := liveSnapshot(t, pid)
	if !strings.Contains(crash, `"File":"/src/testdata/crashers/spin/spin.c"`) {
		t.Errorf("crash.json has no file and line for spin.c:\n%s", crash)
	}
	// The stop can land in hot_inner or in hot_loop. Both stacks end in hot_loop → main.
	for _, want := range []string{"SNAPSHOT stacks of target (c)", "hot_loop → main", "PAUSE"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	runsOn(t, pid)
}

func TestLiveSnapshotGo(t *testing.T) {
	pid := startTarget(t, "go", "build", "/src/testdata/crashers/serve/main.go")
	card, crash := liveSnapshot(t, pid)
	if !strings.Contains(crash, `"File":"/src/testdata/crashers/serve/main.go"`) {
		t.Errorf("crash.json has no full source path for main.go:\n%s", crash)
	}
	// Full source paths: dlv shortens paths that start with its working folder.
	for _, want := range []string{"SNAPSHOT stacks of target (go)", "main.worker"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	runsOn(t, pid)
}

// noDebugger checks that no gdb or dlv is left in the container.
func noDebugger(t *testing.T) {
	t.Helper()
	for range 30 {
		out, _ := exec.Command("sh", "-c", "pidof gdb dlv || true").Output()
		if strings.TrimSpace(string(out)) == "" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("a debugger is still running")
}

// TestLiveSnapshotTimeout: at live.maxPause, the Job stops the debugger, and the target
// runs on. The limit is shorter than the start of gdb or dlv.
func TestLiveSnapshotTimeout(t *testing.T) {
	for name, build := range map[string][]string{
		"gdb": {"gcc", "-g", "-O0", "/src/testdata/crashers/spin/spin.c"},
		"dlv": {"go", "build", "/src/testdata/crashers/serve/main.go"},
	} {
		t.Run(name, func(t *testing.T) {
			pid := startTarget(t, build...)
			p, _ := ReadProc(os.DirFS("/proc"), pid)
			o := SnapshotOptions{MaxPause: 20 * time.Millisecond, Run: RunDebugger(20 * time.Millisecond), Copy: CopyFiles, Dir: t.TempDir()}
			_, _, err := SnapshotPID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "stacks"})
			// A limit during the attach of dlv can leave a SIGSTOP. Then the Job resumes the
			// target, and says so. runsOn below checks the real state either way.
			if !errors.Is(err, ErrTimeLimit) || (!strings.Contains(err.Error(), "runs on") && !strings.Contains(err.Error(), "resumed it")) {
				t.Fatalf("err %v; want the time limit, and a target that runs on or that the Job resumed", err)
			}
			runsOn(t, pid)
			noDebugger(t)
		})
	}
}

// TestLiveSnapshotHelper is the Job of the two tests below. It runs SnapshotPID with a
// debugger that stays attached on an open stdin, and stops at SIGTERM, as the Job does.
func TestLiveSnapshotHelper(t *testing.T) {
	args := strings.Fields(os.Getenv("CORECTX_TEST_DEBUGGER"))
	if len(args) == 0 {
		t.Skip("helper of TestLiveSnapshotJobStopped and TestLiveSnapshotJobKilled")
	}
	pid, _ := strconv.Atoi(os.Getenv("CORECTX_TEST_PID"))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	hold := func(ctx context.Context, _ string, _ []string, _ string) (string, error) {
		runtime.LockOSThread()
		cmd := debuggerCmd(ctx, args[0], args[1:], os.Stdin, os.TempDir())
		err := cmd.Run()
		if ctx.Err() != nil {
			return "", fmt.Errorf("the Job was stopped: %w", ErrStopped)
		}
		return "", err
	}
	p, _ := ReadProc(os.DirFS("/proc"), pid)
	o := SnapshotOptions{MaxPause: time.Minute, Run: hold, Dir: os.TempDir(),
		Copy: func(int, string) (string, []byte, []Skip, error) {
			return fmt.Sprintf("/proc/%d/exe", pid), nil, nil, nil
		}}
	_, _, err := SnapshotPID(ctx, os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{})
	fmt.Println("helper:", err)
	os.Exit(0)
}

var debuggers = map[string]struct {
	build []string
	debug string
}{
	"gdb": {[]string{"gcc", "-g", "-O0", "/src/testdata/crashers/spin/spin.c"}, "gdb -nx -q -p %[1]d"},
	"dlv": {[]string{"go", "build", "/src/testdata/crashers/serve/main.go"}, "dlv attach %[1]d /proc/%[1]d/exe --allow-non-terminal-interactive=true"},
}

// startHelper starts the helper for a target, and waits until the debugger stopped it.
func startHelper(t *testing.T, pid int, debug string) *exec.Cmd {
	t.Helper()
	helper := exec.Command(os.Args[0], "-test.run=^TestLiveSnapshotHelper$")
	helper.Env = append(os.Environ(), "CORECTX_TEST_DEBUGGER="+fmt.Sprintf(debug, pid), fmt.Sprintf("CORECTX_TEST_PID=%d", pid))
	var out strings.Builder
	helper.Stdout = &out
	t.Cleanup(func() {
		if strings.Contains(out.String(), "resumed") {
			t.Log("the Job resumed a target that the debugger left stopped")
		}
	})
	// The test keeps the write end open, so the debugger waits for commands. Wait closes a
	// StdinPipe, and the debugger would then end at EOF, with no need for Pdeathsig.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	helper.Stdin = r
	t.Cleanup(func() { w.Close(); r.Close() })
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if p, err := ReadProc(os.DirFS("/proc"), pid); err == nil && p.State == "t" {
			return helper
		}
		time.Sleep(10 * time.Millisecond)
	}
	helper.Process.Kill()
	t.Fatal("the debugger never stopped the target")
	return nil
}

// TestLiveSnapshotJobStopped: Kubernetes sends SIGTERM to the Job at the worst time, at
// the first stop of the attach. The Job stops the debugger, and resumes a target that a
// leftover SIGSTOP stopped. Ten times for each debugger.
func TestLiveSnapshotJobStopped(t *testing.T) {
	for name, d := range debuggers {
		t.Run(name, func(t *testing.T) {
			for range 10 {
				pid := startTarget(t, d.build...)
				helper := startHelper(t, pid, d.debug)
				helper.Process.Signal(syscall.SIGTERM)
				helper.Wait()
				runsOn(t, pid)
				noDebugger(t)
			}
		})
	}
}

// TestLiveSnapshotJobKilled: SIGKILL, with no grace time, after the attach. Pdeathsig
// kills the debugger, and the kernel resumes the target.
func TestLiveSnapshotJobKilled(t *testing.T) {
	for name, d := range debuggers {
		t.Run(name, func(t *testing.T) {
			pid := startTarget(t, d.build...)
			helper := startHelper(t, pid, d.debug)
			time.Sleep(time.Second) // the attach has ended
			helper.Process.Kill()   // as Kubernetes kills the Job pod
			helper.Wait()
			runsOn(t, pid)
			noDebugger(t)
		})
	}
}

// TestLiveSnapshotLargeGo: a Go service with 1,000 goroutines and a large binary. The
// pause must stay under live.maxPause.
func TestLiveSnapshotLargeGo(t *testing.T) {
	src := filepath.Join(t.TempDir(), "main.go")
	os.WriteFile(src, []byte(`package main

import (
	_ "crypto/tls"
	_ "database/sql"
	_ "encoding/xml"
	_ "net/http"
	_ "text/template"
	"time"
)

func park(ch chan int) { <-ch }

func main() {
	ch := make(chan int)
	for range 1000 {
		go park(ch)
	}
	for {
		time.Sleep(time.Second)
	}
}
`), 0o644)
	pid := startTarget(t, "go", "build", src)
	exe, _ := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	start := time.Now()
	card, crash := liveSnapshot(t, pid)
	t.Logf("binary %d bytes, snapshot %v, crash.json %d bytes", exe.Size(), time.Since(start), len(crash))
	if !strings.Contains(card, "main.park") || !regexp.MustCompile(`THREADS  10[0-9][0-9] total`).MatchString(card) {
		t.Errorf("card:\n%s", card)
	}
	var ms int
	fmt.Sscanf(regexp.MustCompile(`PAUSE    (\d+) ms`).FindString(card), "PAUSE    %d ms", &ms)
	if ms == 0 || ms >= 5000 {
		t.Errorf("pause %d ms, want under live.maxPause of 5000 ms", ms)
	}
	runsOn(t, pid)
}

// TestLiveSnapshotStripped: a stripped binary gives addresses and the module name.
func TestLiveSnapshotStripped(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "target")
	if out, err := exec.Command("sh", "-c", "gcc -O0 -o "+bin+" /src/testdata/crashers/spin/spin.c && strip "+bin).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	run := exec.Command(bin)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	time.Sleep(300 * time.Millisecond)
	card, _ := liveSnapshot(t, run.Process.Pid)
	if !regexp.MustCompile(`\?\? \(target\+0x[0-9a-f]+\)`).MatchString(card) {
		t.Errorf("card has no module and offset for a stripped frame:\n%s", card)
	}
	runsOn(t, run.Process.Pid)
}

func liveProfile(t *testing.T, pid int, seconds int) string {
	t.Helper()
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	o := ProfileOptions{Seconds: seconds, Run: RunDebugger(time.Duration(seconds+30) * time.Second), Copy: CopyFiles, Dir: t.TempDir()}
	files, _, err := ProfilePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "profile"})
	if err != nil {
		t.Fatal(err)
	}
	return string(files["card.md"])
}

const busyGo = `package main

func busy() int {
	x := 0
	for i := 0; ; i++ {
		x += i
	}
}

func main() { busy() }
`

func TestLiveProfileC(t *testing.T) {
	pid := startTarget(t, "gcc", "-g", "-O0", "-fno-omit-frame-pointer", "/src/testdata/crashers/spin/spin.c")
	if card := liveProfile(t, pid, 2); !strings.Contains(card, "main → hot_loop → hot_inner") {
		t.Errorf("card:\n%s", card)
	}
}

func TestLiveProfileGo(t *testing.T) {
	src := filepath.Join(t.TempDir(), "main.go")
	os.WriteFile(src, []byte(busyGo), 0o644)
	pid := startTarget(t, "go", "build", "-gcflags=-l", src)
	if card := liveProfile(t, pid, 2); !strings.Contains(card, "main.busy") {
		t.Errorf("card:\n%s", card)
	}
}

// TestLiveProfileNoFramePointers: the card says why the stacks are short or unnamed.
func TestLiveProfileNoFramePointers(t *testing.T) {
	t.Run("C without frame pointers", func(t *testing.T) {
		if runtime.GOARCH == "arm64" {
			// The stacks are not short there, so the card has nothing to explain. The
			// frame that is missing, main, is a tail call at -O2.
			t.Skip("arm64: gcc keeps frame records in functions that call others; CI checks this on amd64")
		}
		pid := startTarget(t, "gcc", "-O2", "-fomit-frame-pointer", "/src/testdata/crashers/spin/spin.c")
		if card := liveProfile(t, pid, 2); !strings.Contains(card, "frame pointers") {
			t.Errorf("card:\n%s", card)
		}
	})
	t.Run("Go with -s -w", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "main.go")
		os.WriteFile(src, []byte(busyGo), 0o644)
		pid := startTarget(t, "go", "build", "-ldflags=-s -w", src)
		if card := liveProfile(t, pid, 2); !strings.Contains(card, "no symbols") {
			t.Errorf("card:\n%s", card)
		}
	})
}

// TestLiveProfileNoPause: perf samples the target with no stop, during and after.
func TestLiveProfileNoPause(t *testing.T) {
	pid := startTarget(t, "gcc", "-g", "-O0", "-fno-omit-frame-pointer", "/src/testdata/crashers/spin/spin.c")
	stopped := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				close(stopped)
				return
			default:
			}
			if p, err := ReadProc(os.DirFS("/proc"), pid); err == nil && (p.State == "T" || p.State == "t") {
				select {
				case stopped <- p.State:
				default:
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	liveProfile(t, pid, 2)
	close(done)
	if s, ok := <-stopped; ok {
		t.Errorf("the target was in state %s during the profile", s)
	}
	runsOn(t, pid)
}

// TestLiveSnapshotOtherUser: a C target that runs as uid 1000, and a Job with only the
// capabilities of a stacks Job. The stack must reach main.
func TestLiveSnapshotOtherUser(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	bin := filepath.Join(dir, "target")
	if out, err := exec.Command("gcc", "-g", "-O0", "-o", bin, "/src/testdata/crashers/spin/spin.c").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command("setpriv", "--reuid=1000", "--regid=1000", "--clear-groups", bin)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	time.Sleep(300 * time.Millisecond)

	caps := []string{"-all"}
	for _, c := range capabilities(Spec{Kind: "stacks"}) {
		caps = append(caps, "+"+strings.ToLower(string(c)))
	}
	set := strings.Join(caps, ",")
	helper := exec.Command("setpriv", "--bounding-set="+set, "--inh-caps=-all", os.Args[0], "-test.run=^TestLiveSnapshotCapsHelper$")
	helper.Env = append(os.Environ(), fmt.Sprintf("CORECTX_TEST_PID=%d", run.Process.Pid))
	out, err := helper.CombinedOutput()
	if err != nil {
		t.Fatalf("helper with %s: %v\n%s", set, err, out)
	}
	for _, want := range []string{`"Func":"hot_loop"`, `"Func":"main"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("with the capabilities %s, crash.json has no %s:\n%s", set, want, out)
		}
	}
	runsOn(t, run.Process.Pid)
}

// TestLiveSnapshotCapsHelper is the Job of TestLiveSnapshotOtherUser. It prints crash.json.
func TestLiveSnapshotCapsHelper(t *testing.T) {
	pid, _ := strconv.Atoi(os.Getenv("CORECTX_TEST_PID"))
	if pid == 0 {
		t.Skip("helper of TestLiveSnapshotOtherUser")
	}
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	o := SnapshotOptions{MaxPause: 5 * time.Second, Run: RunDebugger(5 * time.Second), Copy: CopyFiles, Dir: t.TempDir()}
	files, _, err := SnapshotPID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "stacks"})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(string(files["crash.json"]))
}

const bigHeapC = `#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static void hold(volatile char *p) {
	for (;;) {
		p[0]++;
		sleep(1);
	}
}

int main(int argc, char **argv) {
	size_t n = (size_t)atoi(argv[1]) << 20;
	char *p = malloc(n);
	memset(p, 0x5a, n);
	hold(p);
}
`

// bigHeap starts a C target that holds a heap of mib MiB that it wrote, as uid 1000 when
// asUser is set. It returns the PID and the binary.
func bigHeap(t *testing.T, mib int, asUser bool) (int, string) {
	t.Helper()
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	src, bin := filepath.Join(dir, "heap.c"), filepath.Join(dir, "heap")
	os.WriteFile(src, []byte(bigHeapC), 0o644)
	if out, err := exec.Command("gcc", "-g", "-O0", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command(bin, strconv.Itoa(mib))
	if asUser {
		run = exec.Command("setpriv", "--reuid=1000", "--regid=1000", "--clear-groups", bin, strconv.Itoa(mib))
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	time.Sleep(time.Duration(300+mib) * time.Millisecond) // the memset
	return run.Process.Pid, bin
}

// stackOf returns the backtrace that gdb reads from a core.
func stackOf(t *testing.T, bin, core string) string {
	t.Helper()
	out, _ := exec.Command("gdb", "-batch", "-nx", "-iex", "set auto-load off", "-ex", "bt", bin, core).CombinedOutput()
	return string(out)
}

func coreOptions(dir string, maxPause time.Duration) SnapshotOptions {
	return SnapshotOptions{MaxPause: maxPause, Run: RunDebugger(maxPause), Copy: CopyFiles, Dir: dir}
}

// TestLiveSnapshotCoreTargetSurvives: gdb writes a core of a running target, the core
// holds its stack down to main, and the target runs after the dump (L3 criteria 2, 6).
func TestLiveSnapshotCoreTargetSurvives(t *testing.T) {
	pid, bin := bigHeap(t, 64, false)
	p, _ := ReadProc(os.DirFS("/proc"), pid)
	dir := t.TempDir()
	files, summary, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(dir, 5*time.Second), ResultMeta{Kind: "core"})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(summary)
	st, err := os.Stat(filepath.Join(dir, "core"))
	if err != nil || st.Size() < 64<<20 {
		t.Fatalf("the core: %v, %v; want 64 MiB or more", st, err)
	}
	if bt := stackOf(t, bin, filepath.Join(dir, "core")); !strings.Contains(bt, " main (") {
		t.Errorf("the stack from the core does not reach main:\n%s", bt)
	}
	if card := string(files["card.md"]); !strings.Contains(card, "PAUSE    ") || !strings.Contains(card, "SIZE     ") {
		t.Errorf("card:\n%s", card)
	}
	runsOn(t, pid)
	noDebugger(t)
}

// TestLiveSnapshotCoreGo: gcore of a Go target, then dlv core reads a stack down to
// main.main, and the target runs on.
func TestLiveSnapshotCoreGo(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "target")
	cmd := exec.Command("go", "build", "-o", bin, "/src/testdata/crashers/serve/main.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command(bin)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	time.Sleep(300 * time.Millisecond)
	pid := run.Process.Pid
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	coreDir := t.TempDir()
	if _, _, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(coreDir, 20*time.Second), ResultMeta{Kind: "core"}); err != nil {
		t.Fatal(err)
	}
	dlv := exec.Command("dlv", "core", bin, filepath.Join(coreDir, "core"), "--allow-non-terminal-interactive=true")
	dlv.Stdin = strings.NewReader("goroutines -t 50\nexit\n")
	out, err := dlv.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "main.main") {
		t.Fatalf("dlv core: %v\n%s", err, out)
	}
	runsOn(t, pid)
	noDebugger(t)
}

// TestLiveCoreExtents: the work of a core Job on a Go target, with the gdb limit from the
// estimate. The extent stream rebuilds a sparse core that dlv reads down to main.main,
// and the core of the dump is gone after the upload.
func TestLiveCoreExtents(t *testing.T) {
	pid, bin := goHold(t)
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	dir, stream, sent := t.TempDir(), filepath.Join(t.TempDir(), "stream"), filepath.Join(t.TempDir(), "binary")
	// No Run: CorePID runs gdb with RunDebugger at the limit from the estimate. The test
	// container has no container ID to pick by, so it starts after the pick of CoreResult.
	o := SnapshotOptions{Copy: CopyFiles, Dir: dir, MaxCore: 2 << 30, DumpRate: 128 << 20}
	files, err := coreResultPID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "core"}, func(dir string) error {
		b, err := os.ReadFile(filepath.Join(dir, "binary"))
		if err != nil {
			return err
		}
		if err := os.WriteFile(sent, b, 0o700); err != nil {
			return err
		}
		f, err := os.Create(stream)
		if err != nil {
			return err
		}
		defer f.Close()
		return WriteExtents(filepath.Join(dir, "core"), f)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"core", "binary", "root"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s: %v; want it deleted after the upload", name, err)
		}
	}
	if c := string(files["crash.json"]); !strings.Contains(c, `"Runtime":"go"`) || !strings.Contains(c, "main.main") {
		t.Errorf("crash.json: %.300s; want the goroutines of a Go target, down to main.main", c)
	}
	bin = sent // dlv reads the binary that went up
	var m ResultMeta
	if err := json.Unmarshal(files["meta.json"], &m); err != nil || m.CoreFormat != CoreFormat || m.CoreLength <= 0 {
		t.Fatalf("meta.json %s: %v; want coreFormat and coreLength", files["meta.json"], err)
	}
	f, err := os.Open(stream)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := filepath.Join(t.TempDir(), "core")
	if err := ReadExtents(f, got, ExtentLimits{Length: m.CoreLength, MaxData: o.MaxCore, MaxExtents: MaxExtents}); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	syscall.Stat(got, &st)
	t.Logf("rebuilt core: length %d, %d bytes on disk", st.Size, st.Blocks*512)
	dlv := exec.Command("dlv", "core", bin, got, "--allow-non-terminal-interactive=true")
	dlv.Stdin = strings.NewReader("goroutines -t 50\nexit\n")
	if out, err := dlv.CombinedOutput(); err != nil || !strings.Contains(string(out), "main.main") {
		t.Fatalf("dlv core: %v\n%s", err, out)
	}
	runsOn(t, pid)
	noDebugger(t)
}

// TestLiveSnapshotCoreSize records VmSize, the resident size, the core file length, and
// the bytes on disk, for a C target and a Go target. The log line is the measurement.
func TestLiveSnapshotCoreSize(t *testing.T) {
	pid, bin := bigHeap(t, 64, false)
	measureCore(t, "c", pid, bin, false)
	pid, bin = goHold(t)
	measureCore(t, "go", pid, bin, true)
}

func measureCore(t *testing.T, kind string, pid int, bin string, goRuntime bool) {
	t.Helper()
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	start := time.Now()
	_, summary, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(dir, 20*time.Second), ResultMeta{Kind: "core"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "core")
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	t.Logf("SIZE %s VmSize=%d RSS=%d swap=%d file=%d disk=%d wall=%s %s",
		kind, p.VmSizeKB<<10, p.RSSKB<<10, p.SwapKB<<10, st.Size, st.Blocks*512, time.Since(start).Round(time.Millisecond), summary)
	if goRuntime {
		dlv := exec.Command("dlv", "core", bin, path, "--allow-non-terminal-interactive=true")
		dlv.Stdin = strings.NewReader("goroutines -t 50\nexit\n")
		out, err := dlv.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "main.main") {
			t.Fatalf("dlv core: %v\n%s", err, out)
		}
	} else if bt := stackOf(t, bin, path); !strings.Contains(bt, " main (") {
		t.Errorf("the stack from the core does not reach main:\n%s", bt)
	}
	runsOn(t, pid)
	noDebugger(t)
}

const goHoldSrc = `package main
import "time"
func main() {
	b := make([]byte, 64<<20)
	for i := range b {
		b[i] = 1
	}
	time.Sleep(time.Hour)
}
`

func goHold(t *testing.T) (int, string) {
	t.Helper()
	return goRun(t, goHoldSrc)
}

// goRun builds a Go target from code, starts it, and waits until it holds 32 MiB.
func goRun(t *testing.T, code string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "main.go"), filepath.Join(dir, "target")
	if err := os.WriteFile(src, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := exec.Command(bin)
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.Process.Kill(); run.Wait() })
	for range 50 {
		p, err := ReadProc(os.DirFS("/proc"), run.Process.Pid)
		if err == nil && p.RSSKB > 32<<10 {
			return run.Process.Pid, bin
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the target did not allocate")
	return 0, ""
}

// TestLiveSnapshotCoreTimeout: a dump of 1 GiB takes longer than a time limit of 100 ms.
// RunDebugger kills gdb, and the target runs on (L3 criterion 7).
func TestLiveSnapshotCoreTimeout(t *testing.T) {
	pid, _ := bigHeap(t, 1024, false)
	p, _ := ReadProc(os.DirFS("/proc"), pid)
	_, _, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(t.TempDir(), 100*time.Millisecond), ResultMeta{Kind: "core"})
	if !errors.Is(err, ErrTimeLimit) {
		t.Fatalf("err %v; want the time limit", err)
	}
	runsOn(t, pid)
	noDebugger(t)
}

// TestLiveSnapshotCoreHelper is the Job of the two tests below. It writes a core of
// CORECTX_TEST_CORE_PID into CORECTX_TEST_CORE_DIR.
func TestLiveSnapshotCoreHelper(t *testing.T) {
	pid, _ := strconv.Atoi(os.Getenv("CORECTX_TEST_CORE_PID"))
	if pid == 0 {
		t.Skip("helper of TestLiveSnapshotCoreJobKilled and TestLiveSnapshotCoreOtherUser")
	}
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	_, summary, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(os.Getenv("CORECTX_TEST_CORE_DIR"), time.Minute), ResultMeta{Kind: "core"})
	fmt.Println("helper:", summary, err)
}

func coreHelper(t *testing.T, pid int, dir string, wrap ...string) *exec.Cmd {
	args := append(wrap, os.Args[0], "-test.run=^TestLiveSnapshotCoreHelper$", "-test.v")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), fmt.Sprintf("CORECTX_TEST_CORE_PID=%d", pid), "CORECTX_TEST_CORE_DIR="+dir)
	return cmd
}

// TestLiveSnapshotCoreJobKilled: SIGKILL to the Job during the dump of 1 GiB. Pdeathsig
// kills gdb, and the kernel resumes the target (L3 criterion 8).
func TestLiveSnapshotCoreJobKilled(t *testing.T) {
	pid, _ := bigHeap(t, 1024, false)
	helper := coreHelper(t, pid, t.TempDir())
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	for range 500 {
		if p, err := ReadProc(os.DirFS("/proc"), pid); err == nil && p.State == "t" {
			stopped = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !stopped {
		helper.Process.Kill()
		t.Fatal("gdb never stopped the target")
	}
	time.Sleep(200 * time.Millisecond) // gdb writes the core now
	helper.Process.Kill()              // as Kubernetes kills the Job pod
	helper.Wait()
	runsOn(t, pid)
	noDebugger(t)
}

// TestLiveSnapshotCoreOtherUser: a target with uid 1000, and a Job with only the
// capabilities of a core Job. The core holds the memory of the target, not zeros, so its
// stack reaches main (L3 criterion 10).
func TestLiveSnapshotCoreOtherUser(t *testing.T) {
	pid, bin := bigHeap(t, 16, true)
	caps := []string{"-all"}
	for _, c := range capabilities(Spec{Kind: "core"}) {
		caps = append(caps, "+"+strings.ToLower(string(c)))
	}
	dir := t.TempDir()
	out, err := coreHelper(t, pid, dir, "setpriv", "--bounding-set="+strings.Join(caps, ","), "--inh-caps=-all").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "helper: core of") {
		t.Fatalf("helper with %v: %v\n%s", caps, err, out)
	}
	if bt := stackOf(t, bin, filepath.Join(dir, "core")); !strings.Contains(bt, " main (") {
		t.Errorf("with %v, the stack from the core does not reach main:\n%s", caps, bt)
	}
	runsOn(t, pid)
}

// lockTargetSrc has 11 threads: main holds lock_m, 8 threads wait for it, and 2 threads
// wait for each other's mutexes.
const lockTargetSrc = `#include <pthread.h>
#include <unistd.h>

static pthread_mutex_t lock_a = PTHREAD_MUTEX_INITIALIZER, lock_b = PTHREAD_MUTEX_INITIALIZER,
		       lock_m = PTHREAD_MUTEX_INITIALIZER;

static void *wait_m(void *arg) { pthread_mutex_lock(&lock_m); return arg; }
static void *take(void *arg) {
	pthread_mutex_t **p = arg;
	pthread_mutex_lock(p[0]);
	usleep(100000);
	pthread_mutex_lock(p[1]);
	return NULL;
}

int main(void) {
	static pthread_mutex_t *ab[] = {&lock_a, &lock_b}, *ba[] = {&lock_b, &lock_a};
	pthread_t t;
	pthread_mutex_lock(&lock_m);
	for (int i = 0; i < 8; i++)
		pthread_create(&t, NULL, wait_m, NULL);
	pthread_create(&t, NULL, take, ab);
	pthread_create(&t, NULL, take, ba);
	for (;;)
		pause();
}
`

// lockCmd matches a gdb lock command of analyse, in the args of a snapshot run.
var lockCmd = regexp.MustCompile(`^(info sharedlibrary|thread apply all -q -s printf "corectx-lock .*)$`)

// withoutLocks runs gdb with the args of a snapshot, less the lock commands.
func withoutLocks(run Debugger) Debugger {
	return func(ctx context.Context, name string, args []string, stdin string) (string, error) {
		var kept []string
		for i := 0; i < len(args); i++ {
			if args[i] == "-ex" && i+1 < len(args) && lockCmd.MatchString(args[i+1]) {
				i++
				continue
			}
			kept = append(kept, args[i])
		}
		return run(ctx, name, kept, stdin)
	}
}

// TestLiveSnapshotLocks: a snapshot of a C target in lock waits names the owner and the
// cycle. It also measures the pause with and without the lock commands (issue #49).
func TestLiveSnapshotLocks(t *testing.T) {
	src := filepath.Join(t.TempDir(), "locks.c")
	if err := os.WriteFile(src, []byte(lockTargetSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	pid := startTarget(t, "gcc", "-g", "-O0", "-pthread", src)
	time.Sleep(500 * time.Millisecond) // the two threads of the cycle take their second lock
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	pauseRe := regexp.MustCompile(`PAUSE    (\d+) ms`)
	const runs = 7
	pauses := map[bool][]int{}
	var card string
	for i := range 2 * runs {
		locks := i%2 == 0
		o := SnapshotOptions{MaxPause: 5 * time.Second, Run: RunDebugger(5 * time.Second), Copy: CopyFiles, Dir: t.TempDir()}
		if !locks {
			o.Run = withoutLocks(o.Run)
		}
		files, _, err := SnapshotPID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", o, ResultMeta{Kind: "stacks"})
		if err != nil {
			t.Fatal(err)
		}
		m := pauseRe.FindStringSubmatch(string(files["card.md"]))
		if m == nil {
			t.Fatalf("no PAUSE line:\n%s", files["card.md"])
		}
		ms, _ := strconv.Atoi(m[1])
		pauses[locks] = append(pauses[locks], ms)
		if locks {
			card = string(files["card.md"])
		}
	}
	for _, locks := range []bool{false, true} {
		ms := slices.Sorted(slices.Values(pauses[locks]))
		t.Logf("lock commands %v: pause median %d ms, range %d to %d ms, %d runs: %v",
			locks, ms[len(ms)/2], ms[0], ms[len(ms)-1], len(ms), pauses[locks])
	}
	if !regexp.MustCompile(`LOCKS    cycle: thread \d+ → thread \d+ → thread \d+`).MatchString(card) ||
		!regexp.MustCompile(`threads \d+ \d+ \d+ \+5 wait for thread \d+`).MatchString(card) {
		t.Errorf("card has no LOCKS line with the cycle and the owner:\n%s", card)
	}
	runsOn(t, pid)
}
