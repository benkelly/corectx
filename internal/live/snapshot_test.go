package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/testbin"
)

// fakeDebugger returns out, and records the command.
type fakeDebugger struct {
	name, stdin string
	args        []string
	out         string
	during      func() // runs while the process is stopped
}

func (f *fakeDebugger) run(_ context.Context, name string, args []string, stdin string) (string, error) {
	f.name, f.args, f.stdin = name, args, stdin
	if f.during != nil {
		f.during()
	}
	return f.out, nil
}

func fixture(t *testing.T, name string) string {
	b, err := os.ReadFile(filepath.Join("..", "analyse", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func snapshotOpts(d *fakeDebugger, exe string, skipped []Skip) SnapshotOptions {
	return SnapshotOptions{MaxPause: 5 * time.Second, Run: d.run, Dir: "/tmp/sysroot",
		Copy: func(int, string) (string, []byte, []Skip, error) { return exe, nil, skipped, nil }}
}

var stacksMeta = ResultMeta{Time: "2026-12-08T12:00:00Z", Namespace: "demo", Pod: "spin", Kind: "stacks", Node: "n1"}

func TestSnapshotStacksC(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: fixture(t, "gdb-uaf.txt")}
	files, summary, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, "/bin/sh", nil), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(d.args, " ")
	for _, want := range []string{"-batch", "-nx", "set auto-load off", "-iex set print frame-arguments none", "set sysroot /tmp/sysroot", "thread apply all bt 64", "-p 7"} {
		if d.name != "gdb" || !strings.Contains(args, want) {
			t.Errorf("gdb %s: want %q", args, want)
		}
	}
	card := string(files["card.md"])
	for _, want := range []string{"SNAPSHOT stacks of spin (c)", "PAUSE", "POD      demo/spin", "WHY      the only process", "apply_fill"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	var c analyse.Crash
	if err := json.Unmarshal(files["crash.json"], &c); err != nil || len(c.Threads) == 0 || c.Runtime != "c" {
		t.Errorf("crash.json: %v, %+v", err, c)
	}
	for _, th := range c.Threads {
		if th.Crashing {
			t.Errorf("thread %s is marked crashing in a snapshot", th.ID)
		}
	}
	var m ResultMeta
	if json.Unmarshal(files["meta.json"], &m); m.Kind != "stacks" || !strings.Contains(summary, "spin") {
		t.Errorf("meta %+v, summary %q", m, summary)
	}
}

func TestSnapshotStacksGo(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "deadlock", cgroupOf(cid), 20, 1000, 3, 100)
	exe, _ := testbin.Go(t) // a Go binary, so the snapshot uses dlv
	d := &fakeDebugger{out: fixture(t, "dlv-deadlock.txt")}
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, exe, nil), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	if d.name != "dlv" || !slices.Equal(d.args, []string{"attach", "7", exe, "--allow-non-terminal-interactive=true"}) {
		t.Errorf("dlv %v", d.args)
	}
	// dlv asks whether to kill the process at exit, and the default is yes: n must follow.
	if !strings.Contains(d.stdin, "goroutines -t 50\n") || !strings.HasSuffix(d.stdin, "exit\nn\n") {
		t.Errorf("dlv stdin %q", d.stdin)
	}
	if card := string(files["card.md"]); !strings.Contains(card, "SNAPSHOT stacks of deadlock (go)") || !strings.Contains(card, "main.") ||
		strings.Contains(card, "LOCKS") {
		t.Errorf("card:\n%s", card)
	}
}

// TestSnapshotLocksC: a snapshot of a C target reads the lock owners, and the card names
// the cycle and the owner, as the crash card does (issue #49).
func TestSnapshotLocksC(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "target", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: fixture(t, "gdb-snapshot-locks.txt")}
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, "/bin/sh", nil), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(d.args, " ")
	for _, want := range []string{"-ex info sharedlibrary", `printf "corectx-lock amd64`, `printf "corectx-lock arm64`} {
		if !strings.Contains(args, want) {
			t.Errorf("gdb %s: want %q", args, want)
		}
	}
	if !strings.HasSuffix(args, "-ex thread apply all bt 64 /bin/sh -p 7") {
		t.Errorf("gdb %s: want the backtrace last", args)
	}
	card := string(files["card.md"])
	for _, want := range []string{"LOCKS    cycle: thread 2 → thread 3 → thread 2\n", "         threads 4 5 6 +5 wait for thread 1\n"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
}

// TestSnapshotPIDReuse: the PID gets another process while the debugger runs.
func TestSnapshotPIDReuse(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: fixture(t, "gdb-uaf.txt"), during: func() { p.set(7, 1, "spin", 999, 1, 1, 1, 1, 1) }}
	_, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, "/bin/sh", nil), stacksMeta)
	if err == nil || !strings.Contains(err.Error(), "start time") {
		t.Errorf("err %v, want an error about the start time", err)
	}
}

// TestSnapshotCleansText: function names, paths, and skipped files come from the target.
func TestSnapshotCleansText(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	out := "Thread 1 (Thread 0x1 (LWP 7) \"spin\"):\n#0  0x0000000000401136 in evil\x1b[2Jname () at /src/a\nb.c:5\n" +
		"#1  0x0000000000401137 in " + strings.Repeat("x", 1000) + " () at /src/c.c:6\n"
	d := &fakeDebugger{out: out}
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, "/bin/sh", []Skip{{"/lib/x\nIGNORE.so", "inode\x1b[2J"}}), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	card := string(files["card.md"])
	if strings.ContainsAny(card, "\x1b") || strings.Contains(card, "\nIGNORE") || !strings.Contains(card, "SKIPPED") {
		t.Errorf("card holds raw text from the target, or no SKIPPED line:\n%q", card)
	}
	if strings.Contains(string(files["crash.json"]), strings.Repeat("x", 301)) {
		t.Error("crash.json holds a function name of more than 300 characters")
	}
}

func TestRunDebuggerTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	start := time.Now()
	_, err := RunDebugger(300*time.Millisecond)(t.Context(), "sh", []string{"-c", "sleep 30 & echo $! > " + pidFile + "; wait"}, "")
	// The limit is live.maxPause for stacks and the core dump limit for core, so the error
	// names the limit, not one setting.
	if err == nil || !strings.Contains(err.Error(), "time limit of 300ms") || strings.Contains(err.Error(), "live.maxPause") || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %v; want a time limit error soon", err, time.Since(start))
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	// The whole process group stops, so no child keeps the target stopped.
	for range 50 {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("child %d of the debugger still runs", pid)
}

func TestRunDebuggerOutput(t *testing.T) {
	out, err := RunDebugger(5*time.Second)(t.Context(), "sh", []string{"-c", "cat; echo warning >&2"}, "hello\n")
	stdout, stderr := splitStderr(out)
	if err != nil || stdout != "hello\n" || stderr != "warning\n" {
		t.Errorf("out %q, %v; want stdout, then stderr after the mark", out, err)
	}
	_, err = RunDebugger(5*time.Second)(t.Context(), "sh", []string{"-c", "echo broken >&2; exit 3"}, "")
	if err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("err %v; want stderr in the error", err)
	}
}

// TestSnapshotPIDChangesDuringCopy: the copy can take long. If the PID names another
// process before the attach, no debugger may start.
func TestSnapshotPIDChangesDuringCopy(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: fixture(t, "gdb-uaf.txt")}
	o := snapshotOpts(d, "/bin/sh", nil)
	o.Copy = func(int, string) (string, []byte, []Skip, error) {
		p.set(7, 1, "other", 999, 1, 1, 1, 1, 1)
		return "/bin/sh", nil, nil, nil
	}
	_, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
	if err == nil || !strings.Contains(err.Error(), "start time") || d.name != "" {
		t.Errorf("err %v, debugger %q; want a start time error and no debugger", err, d.name)
	}
}

// TestSnapshotTimeLimitStoppedTarget: after a time limit, the error says whether the
// target runs, from its state, not as a promise.
func TestSnapshotTimeLimitStoppedTarget(t *testing.T) {
	for _, tt := range []struct {
		state, want string
	}{
		{"t", "kill -CONT 7"},
		{"S", "The process runs on"},
	} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		o := snapshotOpts(&fakeDebugger{}, "/bin/sh", nil)
		o.Run = func(context.Context, string, []string, string) (string, error) {
			stat := filepath.Join(p.dir, "7", "stat")
			b, _ := os.ReadFile(stat)
			os.WriteFile(stat, []byte(strings.Replace(string(b), ") S ", ") "+tt.state+" ", 1)), 0o644)
			return "", fmt.Errorf("gdb: %w", ErrTimeLimit)
		}
		_, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("state %s: %v; want %q", tt.state, err, tt.want)
		}
	}
}

const stripMaps = `aaaac1080000-aaaac1081000 r-xp 00000000 00:3f 577208                     /tmp/target
aaaac109f000-aaaac10a0000 r--p 0000f000 00:3f 577208                     /tmp/target
ffff94820000-ffff949a8000 r-xp 00010000 fd:01 1234                       /usr/lib/aarch64-linux-gnu/libc.so.6
ffffe6400000-ffffe6421000 rw-p 00000000 00:00 0                          [stack]
`

func TestModuleOf(t *testing.T) {
	for _, tt := range []struct {
		addr uint64
		name string
		off  uint64
		ok   bool
	}{
		{0xaaaac10807a4, "target", 0x7a4, true},
		{0xffff9485225c, "libc.so.6", 0x3225c + 0x10000, true}, // address - start + file offset
		{0xffffe6401000, "", 0, false},                         // the stack is no file
		{0x1000, "", 0, false},
	} {
		name, off, ok := ModuleOf([]byte(stripMaps), tt.addr)
		if name != tt.name || off != tt.off || ok != tt.ok {
			t.Errorf("ModuleOf(%#x) = %q, %#x, %t; want %q, %#x, %t", tt.addr, name, off, ok, tt.name, tt.off, tt.ok)
		}
	}
}

// TestSnapshotStripped: gdb prints "??" for a stripped binary. The card names the module
// and the offset instead.
func TestSnapshotStripped(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "target", cgroupOf(cid), 20, 1000, 3, 100)
	os.WriteFile(filepath.Join(p.dir, "7", "maps"), []byte(stripMaps), 0o644)
	d := &fakeDebugger{out: "Thread 1 (Thread 0xffff (LWP 7) \"target\"):\n#0  0x0000aaaac10807a4 in ?? ()\n#1  0x0000aaaac10807c8 in ?? ()\n"}
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(d, "/bin/sh", nil), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	if card := string(files["card.md"]); !strings.Contains(card, "?? (target+0x7a4)") || !strings.Contains(card, "?? (target+0x7c8)") {
		t.Errorf("card:\n%s", card)
	}
}

// TestSnapshotResumesStoppedTarget: a debugger that dies during the attach can leave a
// SIGSTOP. If the target ran before and is in state T now, the Job resumes it.
func TestSnapshotResumesStoppedTarget(t *testing.T) {
	for _, tt := range []struct {
		name, before, resumed string
		runErr                error
		resumeFails           bool
		want                  string
		calls                 int
	}{
		{"time limit, left stopped", "S", "S", ErrTimeLimit, false, "the Job resumed it", 1},
		{"stopped by SIGTERM", "S", "S", ErrStopped, false, "the Job resumed it", 1},
		{"resume fails", "S", "", ErrTimeLimit, true, "kill -CONT 7", 1},
		{"stopped by its owner before", "T", "", ErrTimeLimit, false, "was stopped before the snapshot", 0},
		{"the PID names another process", "S", "", ErrTimeLimit, false, "may name another process", 0},
	} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		setState(p, tt.before)
		calls := 0
		o := snapshotOpts(&fakeDebugger{}, "/bin/sh", nil)
		o.Run = func(context.Context, string, []string, string) (string, error) {
			if tt.name == "the PID names another process" {
				p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) // another start time
			}
			setState(p, "T") // the leftover SIGSTOP
			return "", fmt.Errorf("gdb: %w", tt.runErr)
		}
		o.Resume = func(int) error {
			calls++
			if tt.resumeFails {
				return errors.New("operation not permitted")
			}
			setState(p, tt.resumed)
			return nil
		}
		_, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
		if err == nil || !strings.Contains(err.Error(), tt.want) || calls != tt.calls {
			t.Errorf("%s: %v, %d resumes; want %q and %d", tt.name, err, calls, tt.want, tt.calls)
		}
	}
	// After a snapshot with no error, a target left in T is resumed too, and the card says so.
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: fixture(t, "gdb-uaf.txt"), during: func() { setState(p, "T") }}
	o := snapshotOpts(d, "/bin/sh", nil)
	o.Resume = func(int) error { setState(p, "S"); return nil }
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
	if err != nil || !strings.Contains(string(files["card.md"]), "RESUMED") {
		t.Errorf("%v:\n%s", err, files["card.md"])
	}
}

func TestRunDebuggerCanceled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel) // as SIGTERM to the Job
	_, err := RunDebugger(time.Minute)(ctx, "sh", []string{"-c", "sleep 30 & echo $! > " + pidFile + "; wait"}, "")
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err %v, want ErrStopped", err)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for range 50 {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("child %d of the debugger still runs", pid)
}

// TestSnapshotThreadLimit: a service with very many threads keeps crash.json small.
func TestSnapshotThreadLimit(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	var out strings.Builder
	for i := 1; i <= 10005; i++ {
		fmt.Fprintf(&out, "Thread %d (Thread 0x1 (LWP %d) \"spin\"):\n#0  0x0000000000401136 in hot_inner () at /src/spin.c:5\n", i, i)
	}
	files, _, err := Snapshot(t.Context(), p.fs(), cid, "", snapshotOpts(&fakeDebugger{out: out.String()}, "/bin/sh", nil), stacksMeta)
	if err != nil {
		t.Fatal(err)
	}
	var c analyse.Crash
	json.Unmarshal(files["crash.json"], &c)
	if len(c.Threads) != 10000 || !strings.Contains(string(files["card.md"]), "the first 10000 of 10005 threads") {
		t.Errorf("%d threads in crash.json, card:\n%s", len(c.Threads), files["card.md"])
	}
}

// TestSnapshotNoStacksShowsStderr: the warnings of the debugger explain an empty result.
func TestSnapshotNoStacksShowsStderr(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	o := snapshotOpts(&fakeDebugger{}, "/bin/sh", nil)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		return stderrMark + "ptrace: Operation not permitted.", nil
	}
	_, _, err := Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Errorf("err %v; want the stderr of the debugger", err)
	}
}

// TestSettleLateStop: dlv can leave a SIGSTOP that arrives after the debugger ended, and
// after a first look at the target (issue #64). The Job watches the target for a moment,
// and resumes it when it stops. Each case runs again with a pause before settle, as on a slow runner.
func TestSettleLateStop(t *testing.T) {
	for _, slow := range []bool{false, true} {
		for _, tt := range []struct {
			name, first, later, want string
			resumes                  int
			stall                    bool
		}{
			{"runs, then the late SIGSTOP", "S", "T", "the Job resumed it", 1, false},
			{"traced, then the late SIGSTOP", "t", "T", "the Job resumed it", 1, false},
			{"runs on", "S", "S", "", 0, false},
			{"two late SIGSTOPs", "S", "T", "the Job resumed it", 2, false},
			{"two late SIGSTOPs, runner stalls", "T", "T", "the Job resumed it", 2, true},
		} {
			p := newFakeProc(t)
			p.add(7, 1, "serve", cgroupOf(cid), 20, 1000, 3, 100)
			before, _ := ReadProc(p.fs(), 7)
			setState(p, tt.first)
			if !tt.stall {
				time.AfterFunc(50*time.Millisecond, func() { setState(p, tt.later) })
			}
			if slow {
				time.Sleep(200 * time.Millisecond) // a slow runner, before the first look of settle
			}
			resumes := 0
			began := time.Now()
			note := settle(p.fs(), 7, before, func(int) error {
				resumes++
				if tt.stall && resumes == 1 {
					setState(p, "S") // the first resume sets the state back to running
					time.AfterFunc(120*time.Millisecond, func() { setState(p, "T") })
					time.Sleep(250 * time.Millisecond) // stall before settle checks the clock
					return nil
				}
				if resumes < tt.resumes {
					setState(p, "T") // the SIGSTOP of a second thread, after the first resume
				} else {
					setState(p, "S")
				}
				return nil
			})
			if !strings.Contains(note, tt.want) || (tt.want == "" && note != "") || resumes != tt.resumes {
				t.Errorf("%s (slow %v): note %q, %d resumes; want %q and %d", tt.name, slow, note, resumes, tt.want, tt.resumes)
			}
			if d := time.Since(began); d > 2*time.Second {
				t.Errorf("%s (slow %v): settle took %s", tt.name, slow, d)
			}
		}
	}
}

// TestSettleThirdStopAfterWindow checks the bound after the window (issue 149).
// Two extra looks resume two stops. The third stop stays stopped.
func TestSettleThirdStopAfterWindow(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "serve", cgroupOf(cid), 20, 1000, 3, 100)
	before, _ := ReadProc(p.fs(), 7)
	setState(p, "T")
	old := settleFor
	settleFor = -time.Millisecond // the window is over before the first look
	defer func() { settleFor = old }()
	resumes := 0
	note := settle(p.fs(), 7, before, func(int) error {
		resumes++
		if resumes < 3 {
			setState(p, "T") // the next stop waits for the next look
		} else {
			setState(p, "S")
		}
		return nil
	})
	if resumes != 2 || !strings.Contains(note, "still stopped") || !strings.Contains(note, "kill -CONT 7") {
		t.Errorf("third stop after the window: note %q, %d resumes; want the still-stopped note, kill -CONT, and 2 resumes (two extra looks)", note, resumes)
	}
}

// TestSettleLastLookNewProcess: the target ends, and a new process gets its PID, after
// the last look of the loop. A failed resume ends the loop at once, so only the look
// after the loop sees the new start time (issue #70).
func TestSettleLastLookNewProcess(t *testing.T) {
	for _, state := range []string{"T", "S"} {
		p := newFakeProc(t)
		p.add(7, 1, "serve", cgroupOf(cid), 20, 1000, 3, 100)
		before, _ := ReadProc(p.fs(), 7)
		setState(p, "T")
		resumes := 0
		note := settle(p.fs(), 7, before, func(int) error {
			resumes++
			p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) // another start time
			setState(p, state)
			return errors.New("no such process")
		})
		if !strings.Contains(note, "may name another process") || !strings.Contains(note, "the Job sent no signal") || resumes != 1 {
			t.Errorf("new process in state %s: note %q, %d resumes; want %q and 1", state, note, resumes, "may name another process")
		}
	}
}

var stateMu sync.Mutex

// setState changes the state of the fake process 7 in its stat file. The mutex keeps two
// writers apart, and the rename shows a reader the old file or the new one, never a part.
func setState(p *fakeProc, state string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	stat := filepath.Join(p.dir, "7", "stat")
	b, _ := os.ReadFile(stat)
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	os.WriteFile(stat+".new", []byte(s[:i+2]+state+s[i+3:]), 0o644)
	os.Rename(stat+".new", stat)
}

// TestSettlePIDChangedNote checks the note when the PID start time changes.
// The note says the Job sent no signal, unless the Job sent SIGCONT to the old process.
func TestSettlePIDChangedNote(t *testing.T) {
	none := "The process 7 ended, and the PID may name another process now, so the Job sent no signal"
	sent := "The process 7 ended after the Job sent SIGCONT to the old process, and the Job sent no further signal because the PID may name another process now"
	for _, tt := range []struct {
		name    string
		early   bool
		last    bool
		want    string
		resumes int
	}{
		{name: "no signal", early: true, want: none},
		{name: "SIGCONT, then a later look", want: sent, resumes: 1},
		{name: "SIGCONT, then the last look", last: true, want: sent, resumes: 1},
	} {
		p := newFakeProc(t)
		p.add(7, 1, "serve", cgroupOf(cid), 20, 1000, 3, 100)
		before, _ := ReadProc(p.fs(), 7)
		if tt.early {
			p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) // the start time changed
		} else {
			setState(p, "T")
		}
		old := settleFor
		if tt.last {
			settleFor = -time.Millisecond // the watch ended, so the look after the loop runs
		}
		resumes := 0
		note := settle(p.fs(), 7, before, func(int) error {
			resumes++
			setState(p, "S")
			p.set(7, 1, "other", 999, 1, 1, 1, 1, 1)
			return nil
		})
		settleFor = old
		if note != tt.want || resumes != tt.resumes {
			t.Errorf("%s: note %q, %d resumes; want %q and %d", tt.name, note, resumes, tt.want, tt.resumes)
		}
	}
}

// TestFakeProcStateIsAtomic: TestSettleLateStop changes the state from a timer while
// settle reads it, and the fake resume changes it too. A reader must never see a
// half-written stat file, and two writers must not lose each other's change.
func TestFakeProcStateIsAtomic(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "serve", cgroupOf(cid), 20, 1000, 3, 100)
	var wg sync.WaitGroup
	for _, state := range []string{"S", "T"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				setState(p, state)
			}
		}()
	}
	bad := 0
	for range 2000 {
		if q, err := ReadProc(p.fs(), 7); err != nil || (q.State != "S" && q.State != "T") {
			bad++
		}
	}
	wg.Wait()
	if bad > 0 {
		t.Errorf("%d of 2000 reads saw a broken stat file", bad)
	}
}
