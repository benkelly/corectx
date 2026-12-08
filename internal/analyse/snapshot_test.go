package analyse

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestSnapshotCard(t *testing.T) {
	out, err := os.ReadFile("testdata/gdb-uaf.txt")
	if err != nil {
		t.Fatal(err)
	}
	threads := ParseStacks("c", string(out))
	if len(threads) == 0 {
		t.Fatal("ParseStacks returned no threads")
	}
	for i := range threads {
		threads[i].Crashing = false
	}
	c := &Crash{Runtime: "c", Process: "spin", Threads: threads, Pod: "demo/spin", Node: "n1",
		Time: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	card := c.SnapshotCard(142*time.Millisecond, []string{"WHY      the only process"})
	for _, want := range []string{"SNAPSHOT stacks of spin (c)", "WHEN     2026-12-08 12:00:00 UTC", "POD      demo/spin",
		"NODE     n1", "PAUSE    142 ms", "WHY      the only process", "THREADS  "} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	for _, not := range []string{"CRASH", "WHERE", "crashing"} {
		if strings.Contains(card, not) {
			t.Errorf("a snapshot card has no %q:\n%s", not, card)
		}
	}
	if dlv, _ := os.ReadFile("testdata/dlv-deadlock.txt"); len(ParseStacks("go", string(dlv))) == 0 {
		t.Error("ParseStacks(go) returned no goroutines")
	}
}
