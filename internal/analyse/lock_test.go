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
