package analyse

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func lockCard(t *testing.T, name string, edit func(string) string) string {
	t.Helper()
	out, err := os.ReadFile("testdata/gdb-lock-" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if edit != nil {
		s = edit(s)
	}
	c := &Crash{Runtime: "c", Process: "lockcycle", Signal: "SIGABRT", Threads: parseGDB(s)}
	return c.Card()
}

func wantLines(t *testing.T, card string, want, not []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(card, w+"\n") {
			t.Errorf("card has no line %q:\n%s", w, card)
		}
	}
	for _, n := range not {
		if strings.Contains(card, n) {
			t.Errorf("card has %q:\n%s", n, card)
		}
	}
}

func TestLockCycleC(t *testing.T) {
	card := lockCard(t, "2", nil)
	wantLines(t, card, []string{"LOCKS    cycle: thread 2 → thread 3 → thread 2"}, []string{"thread 1 "})
	if !strings.Contains(card, "lock wait") {
		t.Errorf("the lock wait group is gone:\n%s", card)
	}
}

func TestLockOwner(t *testing.T) {
	wantLines(t, lockCard(t, "3", nil), []string{"         thread 5 waits for thread 2"}, nil)
}

func TestLockCycleThree(t *testing.T) {
	wantLines(t, lockCard(t, "3", nil), []string{"LOCKS    cycle: thread 2 → thread 3 → thread 4 → thread 2"}, nil)
}

func TestLockSelf(t *testing.T) {
	wantLines(t, lockCard(t, "self", nil), []string{"LOCKS    thread 2 waits for a mutex that it holds"}, []string{"cycle:"})
}

func TestLockOwnerUnknown(t *testing.T) {
	noGlibc := func(s string) string {
		return regexp.MustCompile(`(?m)^0x\S+\s+0x\S+\s+.*libc\.so\.6\n`).ReplaceAllString(s, "")
	}
	notFutex := func(s string) string { return strings.ReplaceAll(s, " 98 ", " 73 ") }
	for name, edit := range map[string]func(string) string{"no glibc": noGlibc, "no futex wait": notFutex} {
		card := lockCard(t, "2", edit)
		wantLines(t, card, []string{"LOCKS    threads 2 3 wait, owner not read: corectx reads it from glibc, in a futex wait"},
			[]string{"cycle:", "waits for"})
		if !strings.Contains(card, "lock wait") {
			t.Errorf("%s: the lock wait group is gone:\n%s", name, card)
		}
	}
}

func TestLockOwnerAMD64(t *testing.T) {
	amd64 := func(s string) string {
		s = regexp.MustCompile(`corectx-lock arm64 (\d+) 98 `).ReplaceAllString(s, "corectx-lock amd64 $1 202 ")
		return strings.ReplaceAll(s, "corectx-lock arm64", "corectx-lock other")
	}
	wantLines(t, lockCard(t, "3", amd64), []string{"LOCKS    cycle: thread 2 → thread 3 → thread 4 → thread 2",
		"         thread 5 waits for thread 2"}, nil)
	// The futex number of one architecture does not count on the other.
	swapped := func(s string) string { return strings.ReplaceAll(s, "corectx-lock arm64", "corectx-lock amd64") }
	wantLines(t, lockCard(t, "2", swapped), []string{"LOCKS    threads 2 3 wait, owner not read: corectx reads it from glibc, in a futex wait"}, nil)
}

func TestLockOwnerNotInCore(t *testing.T) {
	gone := func(s string) string {
		return strings.Replace(s, "corectx-lock arm64 2 98 15", "corectx-lock arm64 2 98 99", 1)
	}
	wantLines(t, lockCard(t, "2", gone), []string{"LOCKS    thread 2 waits for LWP 99, not in the core",
		"         thread 3 waits for thread 2"}, []string{"cycle:"})
}

func TestNoLocksLine(t *testing.T) {
	out, _ := os.ReadFile("testdata/gdb-uaf.txt")
	c := &Crash{Runtime: "c", Process: "uaf", Signal: "SIGSEGV", Threads: parseGDB(string(out))}
	if strings.Contains(c.Card(), "LOCKS") {
		t.Errorf("a card with no lock owners has a LOCKS line:\n%s", c.Card())
	}
}

func TestLockCommands(t *testing.T) {
	cmds := strings.Join(crashCommands(), "\n")
	for _, w := range []string{"info sharedlibrary", `"corectx-lock amd64 %d %d %d\n", $_thread, $orig_rax,`,
		`"corectx-lock arm64 %d %d %d\n", $_thread, $x8,`, "$orig_rax == 202 ? ((int*)$rdi)[2] : 0", "$x8 == 98 ? ((int*)$x0)[2] : 0", "thread apply all bt"} {
		if !strings.Contains(cmds, w) {
			t.Errorf("the gdb commands have no %q:\n%s", w, cmds)
		}
	}
}

func TestLockWaiterIntoCycle(t *testing.T) {
	wait := func(id string, lwp, owner int) Thread {
		return Thread{ID: id, LWP: lwp, LockOwner: owner, Frames: []Frame{{Func: "pthread_mutex_lock"}, {Func: "take", File: "/s/l.c"}}}
	}
	c := &Crash{Runtime: "c", Process: "l", Signal: "SIGABRT", Threads: []Thread{wait("2", 102, 105), wait("3", 103, 105), wait("5", 105, 103)}}
	card := c.Card()
	wantLines(t, card, []string{"LOCKS    cycle: thread 3 → thread 5 → thread 3", "         thread 2 waits for thread 5"}, nil)
	if n := strings.Count(card, "cycle:"); n != 1 {
		t.Errorf("%d cycle lines, want 1:\n%s", n, card)
	}
}

// A futex wait on a condition variable or a semaphore, inside a function whose name
// contains pthread_mutex_lock, is not a mutex wait, and neither is a deep glibc frame.
func TestLockFrameNearTop(t *testing.T) {
	out := `0x0000ffffb08919c0  0x0000ffffb09b76d4  Yes (*)     /lib/aarch64-linux-gnu/libc.so.6
corectx-lock arm64 4 98 14
corectx-lock arm64 3 98 15
corectx-lock arm64 2 98 16
Thread 4 (Thread 0xffffaf00f180 (LWP 16)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f2f50 in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#2  0x0000ffffb08f2f54 in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#3  0x0000ffffb08f2f58 in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#4  0x0000ffffb08f2f5c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#5  0x0000ffffb08f9730 in pthread_mutex_lock () from /lib/aarch64-linux-gnu/libc.so.6
#6  0x0000aaaad0c6091c in deep (arg=...) at /s/w.c:30
Thread 3 (Thread 0xffffafe0f180 (LWP 15)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f9730 in pthread_cond_wait () from /lib/aarch64-linux-gnu/libc.so.6
#2  0x0000aaaad0c6091c in my_pthread_mutex_lock_then_wait (arg=...) at /s/w.c:9
Thread 2 (Thread 0xffffb080f180 (LWP 14)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f9730 in sem_wait () from /lib/aarch64-linux-gnu/libc.so.6
#2  0x0000aaaad0c6091c in sem_pthread_mutex_lock_helper (arg=...) at /s/w.c:19
Thread 1 (Thread 0xffffb0a71020 (LWP 12)):
#0  0x0000ffffb08ff1e8 in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000aaaad0c60980 in main () at /s/w.c:40
`
	c := &Crash{Runtime: "c", Process: "w", Signal: "SIGABRT", Threads: parseGDB(out)}
	if card := c.Card(); strings.Contains(card, "LOCKS") {
		t.Errorf("no thread waits for a mutex near the top of its stack, but:\n%s", card)
	}
	// The same lock frame at the top is a mutex wait.
	near := strings.Replace(out, "#1  0x0000ffffb08f2f50 in ?? ()", "#1  0x0000ffffb08f2f50 in __pthread_mutex_lock ()", 1)
	c = &Crash{Runtime: "c", Process: "w", Signal: "SIGABRT", Threads: parseGDB(near)}
	wantLines(t, c.Card(), []string{"LOCKS    thread 4 waits for thread 2"}, nil)
}

// A wait in pthread_mutex_timedlock or pthread_mutex_clocklock is a lock wait.
// A name that only contains those words is not.
func TestLockTimedAndClock(t *testing.T) {
	out := `0x0000ffffb08919c0  0x0000ffffb09b76d4  Yes (*)     /lib/aarch64-linux-gnu/libc.so.6
corectx-lock arm64 4 98 12
corectx-lock arm64 3 98 12
corectx-lock arm64 2 98 12
Thread 4 (Thread 0xffffae80f180 (LWP 16)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f9730 in my_pthread_mutex_timedlock_then_wait (arg=...) at /s/w.c:19
Thread 3 (Thread 0xffffafe0f180 (LWP 15)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f9730 [PAC] in pthread_mutex_clocklock () from /lib/aarch64-linux-gnu/libc.so.6
#2  0x0000aaaad0c6091c [PAC] in take (arg=...) at /s/w.c:12
Thread 2 (Thread 0xffffb080f180 (LWP 14)):
#0  0x0000ffffb08f2f4c in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000ffffb08f9730 [PAC] in pthread_mutex_timedlock () from /lib/aarch64-linux-gnu/libc.so.6
#2  0x0000aaaad0c6091c [PAC] in take (arg=...) at /s/w.c:9
Thread 1 (Thread 0xffffb0a71020 (LWP 12)):
#0  0x0000ffffb08ff1e8 in ?? () from /lib/aarch64-linux-gnu/libc.so.6
#1  0x0000aaaad0c60980 in main () at /s/w.c:40
`
	c := &Crash{Runtime: "c", Process: "w", Signal: "SIGABRT", Threads: parseGDB(out)}
	card := c.Card()
	wantLines(t, card, []string{
		"LOCKS    threads 2 3 wait for thread 1",
		"  1     lock wait              pthread_mutex_timedlock → take  [ids: 2]",
		"  1     lock wait              pthread_mutex_clocklock → take  [ids: 3]",
	}, []string{"thread 4 waits", "lock wait              my_pthread_mutex_timedlock_then_wait"})
}

// With the libc symbols, glibc's lock function is frame 3.
func TestLockWithLibcSymbols(t *testing.T) {
	wantLines(t, lockCard(t, "2-dbg", nil), []string{"LOCKS    cycle: thread 2 → thread 3 → thread 2"}, nil)
}

// Only a lock function of glibc or of the Go sync package, by its whole name, makes the
// role "lock wait". For C, the lock function must be in frames 0 to 4.
func TestLockWaitRole(t *testing.T) {
	stack := func(funcs ...string) Thread {
		th := Thread{ID: "1"}
		for i, f := range funcs {
			th.Frames = append(th.Frames, Frame{Index: i, Func: f})
		}
		return th
	}
	goLock := []string{"runtime.gopark", "runtime.goparkunlock", "runtime.semacquire1",
		"internal/sync.runtime_SemacquireMutex", "internal/sync.(*Mutex).lockSlow"}
	for _, tt := range []struct {
		runtime string
		th      Thread
		want    bool
	}{
		// The two stacks of issue #41.
		{"c", stack("futex_wait", "__new_sem_wait_slow64", "sem_pthread_mutex_lock_helper", "start_thread"), false},
		{"c", stack("futex_wait", "___pthread_cond_wait", "my_pthread_mutex_lock_then_wait", "start_thread"), false},
		{"c", stack("??", "pthread_mutex_lock", "take"), true},
		{"c", stack("??", "pthread_mutex_timedlock", "take"), true},
		{"c", stack("??", "pthread_mutex_clocklock", "take"), true},
		{"c", stack("??", "___pthread_mutex_timedlock64", "take"), true},
		{"c", stack("??", "__GI___pthread_mutex_clocklock64", "take"), true},
		{"c", stack("??", "my_pthread_mutex_timedlock_then_wait", "take"), false},
		{"c", stack("??", "pthread_mutex_clocklock_helper", "take"), false},
		{"c", stack("futex_wait", "__GI___lll_lock_wait", "lll_mutex_lock_optimized", "___pthread_mutex_lock", "take"), true},
		{"c", stack("??", "??", "??", "??", "pthread_mutex_lock", "take"), true},
		{"c", stack("??", "??", "??", "??", "??", "pthread_mutex_lock", "take"), false},
		// A real glibc wait: the lock function is frame 4, the limit.
		{"c", stack("__futex_abstimed_wait_common", "__GI___futex_abstimed_wait64", "__futex_clocklock64",
			"__pthread_mutex_clocklock_common", "___pthread_mutex_clocklock64"), true},
		{"c", stack("__futex_abstimed_wait_common", "__GI___futex_abstimed_wait64", "__futex_clocklock64",
			"__pthread_mutex_clocklock_common", "___pthread_mutex_timedlock64"), true},
		{"c", stack("__futex_abstimed_wait_common64", "__futex_abstimed_wait_common", "__GI___futex_abstimed_wait64",
			"__pthread_rwlock_rdlock_full64", "___pthread_rwlock_rdlock", "rd"), true},
		{"c", stack("??", "pthread_rwlock_wrlock", "wr"), true},
		{"c", stack("??", "pthread_rwlock_timedrdlock64", "rd"), true},
		{"c", stack("??", "sem_wait", "my_rwlock_helper"), false},
		{"go", stack(append(goLock, "internal/sync.(*Mutex).Lock", "sync.(*Mutex).Lock", "main.waitLock", "runtime.goexit")...), true},
		{"go", stack("runtime.gopark", "runtime.semacquire1", "sync.runtime_SemacquireRWMutexR", "sync.(*RWMutex).RLock", "main.read"), true},
		{"go", stack("runtime.gopark", "runtime.semacquire1", "sync.runtime_SemacquireRWMutex", "sync.(*RWMutex).Lock", "main.write"), true},
		{"go", stack("runtime.gopark", "runtime.chanrecv1", "main.(*chanMutex).Lock", "main.main"), false},
		{"go", stack("runtime.gopark", "runtime.chanrecv1", "main.(*chanMutex).RLock", "main.main"), false},
	} {
		c := &Crash{Runtime: tt.runtime}
		if _, role := c.rank(tt.th); (role == "lock wait") != tt.want {
			t.Errorf("%v: role %q, want lock wait %v", tt.th.Frames, role, tt.want)
		}
	}
}
