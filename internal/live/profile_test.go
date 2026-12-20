package live

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func perfFixture(t *testing.T) string {
	b, err := os.ReadFile("testdata/perf-spin.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParsePerf(t *testing.T) {
	p := ParsePerf("spin", perfFixture(t))
	if p.Samples != 100 {
		t.Errorf("%d samples, want 100", p.Samples)
	}
	top, n := "", 0
	for k, v := range p.Folded {
		if v > n {
			top, n = k, v
		}
	}
	if !strings.HasPrefix(top, "spin;_start;__libc_start_main;[libc.so.6];main;hot_loop;hot_inner") {
		t.Errorf("top folded stack %q (%d)", top, n)
	}
	if p.Self["hot_inner"] < 90 || p.Short != 0 || p.Unnamed != 0 {
		t.Errorf("self %v, short %d, unnamed %d", p.Self, p.Short, p.Unnamed)
	}
}

// profileRun is a fake perf: record writes nothing, script returns out.
type profileRun struct {
	calls [][]string
	out   string
}

func (f *profileRun) run(_ context.Context, name string, args []string, _ string) (string, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if len(args) > 0 && args[0] == "script" {
		return f.out, nil
	}
	return "", nil
}

func profileOpts(f *profileRun) ProfileOptions {
	return ProfileOptions{Seconds: 3, Run: f.run, Dir: "/tmp/profile",
		Copy: func(int, string) (string, []byte, []Skip, error) { return "/proc/7/exe", nil, nil, nil }}
}

// TestProfileFolded: profile.folded has one stack and its count on each line, for flame
// graph tools, and the card shows the top stacks and functions.
func TestProfileFolded(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 1, 100)
	f := &profileRun{out: perfFixture(t)}
	files, summary, err := Profile(t.Context(), p.fs(), cid, "", profileOpts(f), ResultMeta{Namespace: "demo", Pod: "spin", Kind: "profile"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("perf calls %v, want record and script", f.calls)
	}
	record, script := strings.Join(f.calls[0], " "), strings.Join(f.calls[1], " ")
	for _, want := range []string{"perf record", "-e cpu-clock", "-F 99", "-g", "-p 7", "-- sleep 3"} {
		if !strings.Contains(record, want) {
			t.Errorf("record %q: want %q", record, want)
		}
	}
	if !strings.Contains(script, "perf script") || !strings.Contains(script, "--symfs /tmp/profile/sysroot") {
		t.Errorf("script %q", script)
	}
	line := regexp.MustCompile(`^\S.* (\d+)$`)
	sum := 0
	for l := range strings.Lines(strings.TrimSpace(string(files["profile.folded"]))) {
		m := line.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			t.Errorf("profile.folded line %q is not 'stack count'", l)
			continue
		}
		n, _ := strconv.Atoi(m[1])
		sum += n
	}
	if sum != 100 {
		t.Errorf("profile.folded has %d samples, want 100", sum)
	}
	card := string(files["card.md"])
	for _, want := range []string{"PROFILE  cpu of spin (pid 7) in demo/spin", "SAMPLES  100", "TOP STACKS", "main → hot_loop → hot_inner",
		"TOP FUNCTIONS", "hot_inner"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	if !strings.Contains(summary, "hot_inner") {
		t.Errorf("summary %q", summary)
	}
}

// TestProfileNoFramePointers: short stacks, or leaves with no symbol, get a note.
func TestProfileNoFramePointers(t *testing.T) {
	sample := func(frames ...string) string {
		s := "spin      13 84034.735315:   10101010 cpu-clock: \n"
		for _, f := range frames {
			s += "\t    aaaaaf7207a4 " + f + "\n"
		}
		return s + "\n"
	}
	for _, tt := range []struct {
		name, out, want string
	}{
		{"short", strings.Repeat(sample("hot_inner+0x3c (/tmp/spin)"), 10), "frame pointers"},
		{"unnamed", strings.Repeat(sample("[unknown] (/tmp/spin)", "[unknown] (/tmp/spin)", "[unknown] (/tmp/spin)"), 10), "no symbols"},
	} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 1, 100)
		files, _, err := Profile(t.Context(), p.fs(), cid, "", profileOpts(&profileRun{out: tt.out}), ResultMeta{Kind: "profile"})
		if err != nil || !strings.Contains(string(files["card.md"]), tt.want) {
			t.Errorf("%s: %v, card:\n%s", tt.name, err, files["card.md"])
		}
	}
}

// TestProfileCleansText: symbols come from the target.
func TestProfileCleansText(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 1, 100)
	out := "spin 13 1.0:   10101010 cpu-clock: \n\t    1 evil\x1b[2Jname+0x1 (/tmp/spin)\n\t    2 f;g+0x1 (/tmp/spin)\n\t    3 _start+0x1 (/tmp/spin)\n\n"
	files, _, err := Profile(t.Context(), p.fs(), cid, "", profileOpts(&profileRun{out: out}), ResultMeta{Kind: "profile"})
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range files {
		if strings.ContainsRune(string(b), '\x1b') {
			t.Errorf("%s holds an escape sequence", name)
		}
	}
	// ";" separates the frames of a folded stack, so a symbol cannot hold one.
	if folded := strings.TrimSpace(string(files["profile.folded"])); strings.Count(folded, ";") != 3 {
		t.Errorf("profile.folded %q: want 4 frames", folded)
	}
}

// leafSamples is n samples of perf script with this innermost frame, under main and _start.
func leafSamples(n int, leaf string) string {
	return strings.Repeat("spin 13 1.0:   10101010 cpu-clock: \n\t    1 "+leaf+"\n\t    2 main+0x1 (/tmp/spin)\n\t    3 _start+0x1 (/tmp/spin)\n\n", n)
}

// TestParsePerfUnknown: a frame with no symbol gets the name of its module in brackets.
// With no module, or with the module [unknown], the name is [unknown] (issue 152).
func TestParsePerfUnknown(t *testing.T) {
	p := ParsePerf("spin", leafSamples(1, "[unknown] ([unknown])")+leafSamples(1, "[unknown]")+leafSamples(1, "[unknown] (/tmp/spin)"))
	if want := map[string]int{"[unknown]": 2, "[spin]": 1}; !maps.Equal(p.Self, want) {
		t.Errorf("self %v, want %v", p.Self, want)
	}
}

// TestProfileHotShare: meta.json lists a function as hot only when its own samples are at
// least 5% of the samples of the profile. One stray sample is not a hot function.
func TestProfileHotShare(t *testing.T) {
	flat := ""
	for i := range 30 {
		flat += leafSamples(2, fmt.Sprintf("f%d+0x1 (/tmp/spin)", i))
	}
	for _, tt := range []struct {
		name, out string
		samples   int
		want      []string
	}{
		{"one stray sample", leafSamples(99, "hot_inner+0x3c (/tmp/spin)") + leafSamples(1, "[unknown] ([unknown])"), 100, []string{"hot_inner"}},
		{"exactly 5%", leafSamples(19, "hot_inner+0x3c (/tmp/spin)") + leafSamples(1, "edge+0x1 (/tmp/spin)"), 20, []string{"hot_inner", "edge"}},
		{"no function at 5%", flat, 60, nil},
	} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 1, 100)
		files, _, err := Profile(t.Context(), p.fs(), cid, "", profileOpts(&profileRun{out: tt.out}), ResultMeta{Kind: "profile"})
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		var m ResultMeta
		if err := json.Unmarshal(files["meta.json"], &m); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if m.Samples != tt.samples || !slices.Equal(m.HotFunctions, tt.want) {
			t.Errorf("%s: %d samples and hot functions %q, want %d and %q", tt.name, m.Samples, m.HotFunctions, tt.samples, tt.want)
		}
	}
}

// TestProfilePIDChanges: perf must never sample another process, and a profile of another
// process must never get a card.
func TestProfilePIDChanges(t *testing.T) {
	for _, when := range []string{"copy", "record"} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 1, 100)
		f := &profileRun{out: perfFixture(t)}
		o := profileOpts(f)
		change := func() { p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) }
		if when == "copy" {
			o.Copy = func(int, string) (string, []byte, []Skip, error) { change(); return "/proc/7/exe", nil, nil, nil }
		} else {
			o.Run = func(ctx context.Context, name string, args []string, in string) (string, error) {
				if args[0] == "record" {
					change()
				}
				return f.run(ctx, name, args, in)
			}
		}
		files, _, err := Profile(t.Context(), p.fs(), cid, "", o, ResultMeta{Kind: "profile"})
		if err == nil || !strings.Contains(err.Error(), "start time") || files != nil {
			t.Errorf("change during %s: %v; want a start time error and no files", when, err)
		}
		if when == "copy" && len(f.calls) != 0 {
			t.Errorf("perf ran %v after the PID changed during the copy", f.calls)
		}
		if when == "record" {
			for _, c := range f.calls {
				if c[1] == "script" {
					t.Error("perf script ran after the PID changed during perf record")
				}
			}
		}
	}
}
