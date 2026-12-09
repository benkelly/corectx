package analyse

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestCardsHoldNoValues: gdb prints argument values in bt. The parser keeps none.
func TestCardsHoldNoValues(t *testing.T) {
	b, err := os.ReadFile("testdata/gdb-secrets-bt.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "AKIAIOSFODNN7EXAMPLE") {
		t.Fatal("the fixture must hold the value, to test that it is dropped")
	}
	c := &Crash{Runtime: "c", Process: "s", Signal: "SIGABRT", Threads: ParseStacks("c", string(b))}
	j, _ := json.Marshal(c)
	for name, out := range map[string]string{"crash card": c.Card(), "snapshot card": c.SnapshotCard(0, nil), "crash.json": string(j)} {
		if strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(out, "0xffffd182c540") {
			t.Errorf("%s holds a frame argument value:\n%s", name, out)
		}
	}
}

// TestStackRunsPrintNoValues: every gdb run gets frame-arguments none before the core
// loads, so no stack line holds a value.
func TestStackRunsPrintNoValues(t *testing.T) {
	args := gdbArgs("core", "binary", "/sysroot", "thread apply all bt")
	i := slices.Index(args, "set print frame-arguments none")
	if i < 1 || args[i-1] != "-iex" || i > slices.Index(args, "binary") {
		t.Errorf("gdb args %q: want -iex \"set print frame-arguments none\" before the binary", args)
	}
}
