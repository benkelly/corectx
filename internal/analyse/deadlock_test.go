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
	if card := c.Card(); strings.Contains(card, "deadlock") || strings.Contains(card, "WAITS") {
		t.Errorf("an idle server is not a deadlock:\n%s", card)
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
