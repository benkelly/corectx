package baseline

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/benkelly/corectx/internal/analyse"
)

// TestBaselineSectionLimits: the card section keeps its limits with more hints than a
// crash gives: at most 10 lines after the head, each of at most 200 characters, and at
// most 2,000 characters.
func TestBaselineSectionLimits(t *testing.T) {
	// BL3 gives at most 8 lines, so these limits need more hints than a crash has yet.
	for _, n := range []int{20, 300} {
		many := &Comparison{Name: "shop/web-v1", by: "bob"}
		for i := range 15 {
			many.hints = append(many.hints, hint{item: "mapped", what: fmt.Sprintf("new %d %s", i, strings.Repeat("x", n)), class: "unknown"})
		}
		sec := strings.Split(strings.TrimSuffix(many.Section([]string{"unknown"}), "\n"), "\n")
		size := 0
		for _, l := range sec {
			size += utf8.RuneCountInString(l) + 1
			if utf8.RuneCountInString(l) > 200 {
				t.Errorf("names of %d runes: a line of %d characters", n, utf8.RuneCountInString(l))
			}
		}
		if len(sec) > 11 || size > 2000 || !strings.Contains(sec[len(sec)-1], "more lines: call compare_baseline") {
			t.Errorf("15 hints with names of %d runes: %d lines after the head, %d characters:\n%s", n, len(sec)-1, size, strings.Join(sec, "\n"))
		}
	}
}

// TestNamesOffNotCompared: with Names false, the tool and the card show the exact
// sentence, and no name from the fixture.
func TestNamesOffNotCompared(t *testing.T) {
	var b baseline
	b.Metadata.Name = "web-v1"
	b.Spec.Approval = &struct{ By, At string }{By: "bob", At: "2026-12-14T09:00:00Z"}
	b.Spec.Expected.Build.ID = "go:aaaa"
	b.Spec.Expected.Names = &struct{ Env, Args []string }{Env: []string{"PATH"}, Args: []string{"--port"}}
	m := &CrashMeta{Container: "app", Build: &analyse.Build{ID: "go:aaaa"},
		Names: &analyse.ProcNames{Env: []string{"FEATURE_X"}, Args: []string{"--port"}}}
	o := &Baselines{Names: false, Compare: []string{"build", "names"}, Show: []string{"config", "version", "unknown"}}
	c := o.compare(&approvedBaseline{b: &b, at: time.Unix(1, 0).UTC()}, m)
	const sentence = "not compared: baselines.names is off"
	tool, card := c.Full(nil), c.Section(o.Show)
	if !strings.Contains(tool, sentence) {
		t.Errorf("tool has no %q:\n%s", sentence, tool)
	}
	if !strings.Contains(card, sentence) {
		t.Errorf("card has no %q:\n%s", sentence, card)
	}
	for _, name := range []string{"FEATURE_X", "PATH", "--port"} {
		if strings.Contains(tool+card, name) {
			t.Errorf("name %q is shown with baselines.names off:\n%s\n%s", name, tool, card)
		}
	}
}

// TestRSSMiB: resident memory in kB becomes MiB, rounded up. The recorder and the
// comparison both use it (BL5 criteria 3 and 8).
func TestRSSMiB(t *testing.T) {
	for kb, want := range map[int64]int64{0: 0, 1: 1, 1024: 1, 1025: 2, 61440: 60} {
		if got := RSSMiB(kb); got != want {
			t.Errorf("RSSMiB(%d) = %d, want %d", kb, got, want)
		}
	}
}
