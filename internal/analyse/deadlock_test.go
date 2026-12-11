package analyse

import (
	"os"
	"strings"
	"testing"
)

const noCrashing = "unknown: no thread or goroutine marked as crashing"

func loadGo(t *testing.T, name string) *Crash {
	t.Helper()
	out, err := os.ReadFile("testdata/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return &Crash{Runtime: "go", Process: "svc", Signal: "SIGABRT", Threads: parseDLV(string(out))}
}

func TestDeadlockIdleServer(t *testing.T) {
	c := loadGo(t, "dlv-idle")
	if got := c.Where(); got != noCrashing {
		t.Errorf("Where() = %q, want %q", got, noCrashing)
	}
	card := c.Card()
	if strings.Contains(card, "deadlock") {
		t.Errorf("an idle server is not a deadlock:\n%s", card)
	}
	if !strings.Contains(card, "WHERE    "+noCrashing+"\nWAITS    1 IO wait\n         1 select (no cases)\nTHREADS") {
		t.Errorf("no WAITS line after WHERE:\n%s", card)
	}
}

func TestDeadlockNeedsAllWaiting(t *testing.T) {
	for _, state := range []string{"", "IO wait", "sleep", "select", "syscall"} {
		c := loadGo(t, "dlv-deadlock")
		for i, th := range c.Threads {
			if th.State == "chan receive" {
				c.Threads[i].State = state
				break
			}
		}
		if got := c.Where(); got != noCrashing {
			t.Errorf("one goroutine in %q: Where() = %q, want %q", state, got, noCrashing)
		}
	}
	c := &Crash{Runtime: "go", Threads: []Thread{{ID: "2", State: "chan receive", Frames: []Frame{{Func: "runtime.gopark"}}}}}
	if got := c.Where(); got != noCrashing {
		t.Errorf("no goroutine with application code: Where() = %q, want %q", got, noCrashing)
	}
}

func TestDeadlockNotCrash(t *testing.T) {
	c := loadGo(t, "dlv-deadlock")
	c.Threads[0].Crashing = true
	if got := c.Where(); strings.Contains(got, "deadlock") {
		t.Errorf("Where() = %q, want the crash site", got)
	}
	if card := c.Card(); strings.Contains(card, "WAITS") {
		t.Errorf("a crash card has no WAITS line:\n%s", card)
	}
	c = loadGo(t, "dlv-deadlock")
	c.Runtime = "c"
	if got := c.Where(); got != noCrashing {
		t.Errorf("C: Where() = %q, want %q", got, noCrashing)
	}
	if card := c.Card(); strings.Contains(card, "WAITS") {
		t.Errorf("a C card has no WAITS line:\n%s", card)
	}
}

func TestSnapshotWaits(t *testing.T) {
	c := loadGo(t, "dlv-deadlock")
	card := c.SnapshotCard(0, nil)
	if !strings.Contains(card, "WAITS    52 chan receive\n         1 sync.Mutex.Lock\n         1 sync.WaitGroup.Wait\n") {
		t.Errorf("no WAITS line:\n%s", card)
	}
	if strings.Contains(card, "deadlock") {
		t.Errorf("a snapshot card makes no deadlock claim:\n%s", card)
	}
}

func TestDeadlockWakerWithoutOwnCode(t *testing.T) {
	for _, state := range []string{"", "IO wait", "sleep", "select", "syscall"} {
		c := loadGo(t, "dlv-deadlock")
		c.Threads = append(c.Threads, Thread{ID: "99", State: state, Frames: []Frame{
			{Func: "runtime.gopark"}, {Func: "net/http.(*Server).ListenAndServe"}, {Func: "runtime.goexit"}}})
		if got := c.Where(); got != noCrashing {
			t.Errorf("a listener in %q: Where() = %q, want %q", state, got, noCrashing)
		}
	}
	c := loadGo(t, "dlv-shutdown")
	if got := c.Where(); got != noCrashing {
		t.Errorf("shutdown server: Where() = %q, want %q", got, noCrashing)
	}
	card := c.Card()
	if strings.Contains(card, "deadlock") {
		t.Errorf("a server with a listener goroutine is not a deadlock:\n%s", card)
	}
	if !strings.Contains(card, "WHERE    "+noCrashing+"\nWAITS    3 chan receive\nTHREADS") {
		t.Errorf("no WAITS line after WHERE:\n%s", card)
	}
}

func TestDeadlockRuntimeIdle(t *testing.T) {
	c := loadGo(t, "dlv-deadlock")
	for _, state := range []string{"GC worker (idle)", "GC worker (active)", "finalizer wait", "cleanup wait"} {
		c.Threads = append(c.Threads, Thread{ID: "99", State: state, Frames: []Frame{{Func: "runtime.gopark"}, {Func: "runtime.goexit"}}})
	}
	c.Threads = append(c.Threads, Thread{ID: "17", Frames: []Frame{{Func: "runtime.goexit"}}}) // a dead goroutine of an extra M
	want := "possible deadlock: all 54 goroutines with application code wait"
	if got := c.Where(); got != want {
		t.Errorf("Where() = %q, want %q", got, want)
	}
}

func TestParseDLVWaitSince(t *testing.T) {
	c := loadGo(t, "dlv-shutdown")
	states := map[string]string{}
	for _, th := range c.Threads {
		states[th.ID] = th.State
	}
	for id, want := range map[string]string{"1": "chan receive", "21": "chan receive", "23": "IO wait", "24": "GC worker (idle)", "17": ""} {
		if states[id] != want {
			t.Errorf("goroutine %s: state %q, want %q", id, states[id], want)
		}
	}
}
