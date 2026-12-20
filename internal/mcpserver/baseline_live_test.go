package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
	"github.com/benkelly/corectx/internal/live"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

// statsFix is the meta.json of a stats result, as the Job writes it.
type statsFix struct {
	Time      string         `json:"time"`
	Namespace string         `json:"namespace"`
	Pod       string         `json:"pod"`
	Kind      string         `json:"kind"`
	Owner     *analyse.Owner `json:"owner,omitempty"`
	Container string         `json:"container,omitempty"`
	ImageID   string         `json:"imageID,omitempty"`
	Build     *analyse.Build `json:"build,omitempty"`
}

// sampleFix is one sample of stats.json.
type sampleFix struct {
	Second  int   `json:"second"`
	RSSKB   int64 `json:"rssKB"`
	Threads int   `json:"threads"`
	Files   *int  `json:"files,omitempty"`
}

// fullStats is a stats result with full of the Deployment web, of the build of
// baseBaseline.
func fullStats() statsFix {
	return statsFix{Time: "2026-12-08T12:00:00Z", Namespace: "shop", Pod: "web-7d9f8b6c4-x2xkq", Kind: "stats",
		Owner: &analyse.Owner{Kind: "Deployment", Name: "web"}, Container: "app",
		ImageID: "docker.io/library/web@" + digA, Build: &analyse.Build{ID: "go:aaaa"}}
}

// noFullStats is fullStats without full: no build ID, and no count of open files.
func noFullStats() statsFix {
	s := fullStats()
	s.Build = &analyse.Build{None: "stats reads no executable"}
	return s
}

// steady returns n samples with 20 threads, 100 MiB, and 15 open files with full: in
// every range of rangeBaseline.
func steady(n int, full bool) []sampleFix {
	s := make([]sampleFix, n)
	for i := range s {
		s[i] = sampleFix{Second: i, RSSKB: 100 << 10, Threads: 20}
		if full {
			s[i].Files = ptr(15)
		}
	}
	return s
}

func writeStats(t *testing.T, root, id string, m statsFix, samples []sampleFix) {
	t.Helper()
	dir := filepath.Join(root, "live", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := json.Marshal(map[string]any{"pid": 7, "comm": "web", "reason": "the only process", "samples": samples})
	if err != nil {
		t.Fatal(err)
	}
	card := "STATS  web (pid 7) in shop/web-7d9f8b6c4-x2xkq\nWHEN   2026-12-08T12:00:00Z, 10 s, one sample each second\nTHREADS  20\n"
	for name, b := range map[string][]byte{"card.md": []byte(card), "meta.json": meta, "stats.json": stats} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// statsRoot holds one stats result with the ID liveID.
func statsRoot(t *testing.T, m statsFix, samples []sampleFix) string {
	root := t.TempDir()
	writeStats(t, root, liveID, m, samples)
	return root
}

// liveBlSession is blSession with the live tools.
func liveBlSession(t *testing.T, root string, objs ...*unstructured.Unstructured) *mcp.ClientSession {
	t.Helper()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{live.Resource: "InspectRequestList"})
	l := &Live{Dyn: dyn, Requester: "alice", MaxOpen: 20, Wait: time.Second, Poll: 10 * time.Millisecond}
	return blSession(t, root, Options{Live: l}, objs...)
}

// compareLive runs compare_baseline on liveID in shop.
func compareLive(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": "shop", "id": liveID})
	if isErr {
		t.Fatalf("compare_baseline on a live ID: %s", out)
	}
	return out
}

// item returns the state of one item in the ITEMS list of compare_baseline.
func item(out, name string) string {
	for l := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(l, "  "+name+" "); ok && !strings.HasSuffix(strings.TrimSpace(l), "config") {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// TestBaselineHotFunctions: BL8 criterion 1. A profile whose top 5 has a function that is
// not in the baseline gives one difference, and the shown name is cleaned. A function
// outside the top 5, and a function that the baseline has but the top 5 does not, are not
// differences.
func TestBaselineHotFunctions(t *testing.T) {
	const id = "1796731180-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	root := t.TempDir()
	dir := filepath.Join(root, "live", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"namespace": "shop", "pod": "web-0", "kind": "profile", "container": "app",
		"owner":   map[string]any{"kind": "Deployment", "name": "web"},
		"imageID": "docker.io/library/web@" + digA,
		"build":   map[string]any{"id": "go:aaaa"},
		"samples": baseline.MinProfileSamples,
		// The first 5 are the top 5. hot\x00fn is new. only_sixth is outside the top 5.
		"hot_functions": []string{"alpha", "beta", "gamma", "delta", "hot\x00fn", "only_sixth"},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "card.md"), []byte("PROFILE  cpu of web\n"), 0o644)
	bln := baseBaseline()
	bln.Hot = []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{live.Resource: "InspectRequestList"})
	o := Options{Live: &Live{Dyn: dyn, Requester: "alice", MaxOpen: 20, Wait: time.Second, Poll: 10 * time.Millisecond},
		Baselines: &baseline.Baselines{Compare: []string{"hotFunctions"},
			Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
			Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	cs := blSession(t, root, o, bln.obj())
	out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": "shop", "id": id})
	if isErr || !strings.Contains(out, "hot?fn") || strings.Contains(out, "only_sixth") || strings.Contains(out, "epsilon") || strings.Count(out, "config") != 1 || strings.Contains(out, "hot\x00fn") {
		t.Errorf("a new top function must give one config difference, and the shown name must be cleaned:\n%s", out)
	}
	card, isErr := call(t, cs, "get_live", map[string]any{"id": id})
	if isErr || !strings.HasPrefix(card, "PROFILE  cpu of web") || !strings.Contains(card, "BASELINE shop/web-v1") || !strings.Contains(card, "hot?fn") || strings.Contains(card, "only_sixth") {
		t.Errorf("the profile card must have the BASELINE section with the new top function:\n%s", card)
	}
}

// TestBaselineTooFewSamples: a profile under MinProfileSamples is not compared. The
// sentence is "not compared: too few samples".
func TestBaselineTooFewSamples(t *testing.T) {
	const id = "1796731182-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	root := t.TempDir()
	dir := filepath.Join(root, "live", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"namespace": "shop", "pod": "web-0", "kind": "profile", "container": "app",
		"owner":         map[string]any{"kind": "Deployment", "name": "web"},
		"imageID":       "docker.io/library/web@" + digA,
		"build":         map[string]any{"id": "go:aaaa"},
		"samples":       baseline.MinProfileSamples - 1,
		"hot_functions": []string{"only_here"},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "card.md"), []byte("PROFILE  cpu of web\n"), 0o644)
	bln := baseBaseline()
	bln.Hot = []string{"other"}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{live.Resource: "InspectRequestList"})
	o := Options{Live: &Live{Dyn: dyn, Requester: "alice", MaxOpen: 20, Wait: time.Second, Poll: 10 * time.Millisecond},
		Baselines: &baseline.Baselines{Compare: []string{"hotFunctions"},
			Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
			Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	out, isErr := call(t, blSession(t, root, o, bln.obj()), "compare_baseline", map[string]any{"namespace": "shop", "id": id})
	if isErr || !strings.Contains(out, "not compared: too few samples") || strings.Contains(out, "only_here") {
		t.Errorf("want %q and not the function name:\n%s", "not compared: too few samples", out)
	}
}

// TestBaselineFlatProfile: a profile with enough samples and no function at 5% has no
// hot function. So it has no new hot function, and the line does not say "no profile".
func TestBaselineFlatProfile(t *testing.T) {
	const id = "1796731183-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	root := t.TempDir()
	dir := filepath.Join(root, "live", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{
		"namespace": "shop", "pod": "web-0", "kind": "profile", "container": "app",
		"owner":   map[string]any{"kind": "Deployment", "name": "web"},
		"imageID": "docker.io/library/web@" + digA,
		"build":   map[string]any{"id": "go:aaaa"},
		"samples": baseline.MinProfileSamples,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "card.md"), []byte("PROFILE  cpu of web\n"), 0o644)
	bln := baseBaseline()
	bln.Hot = []string{"other"}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{live.Resource: "InspectRequestList"})
	o := Options{Live: &Live{Dyn: dyn, Requester: "alice", MaxOpen: 20, Wait: time.Second, Poll: 10 * time.Millisecond},
		Baselines: &baseline.Baselines{Compare: []string{"hotFunctions"},
			Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
			Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	out, isErr := call(t, blSession(t, root, o, bln.obj()), "compare_baseline", map[string]any{"namespace": "shop", "id": id})
	if isErr || !strings.Contains(out, "hotFunctions same: 0 functions") || !strings.Contains(out, "No differences.") || strings.Contains(out, "has no profile") {
		t.Errorf("want %q and no difference:\n%s", "hotFunctions same: 0 functions", out)
	}
}

// TestCompareBaselineLive: BL6 criterion 1. compare_baseline takes the live ID of a stats
// result with full, and compares its build and each range.
func TestCompareBaselineLive(t *testing.T) {
	cs := liveBlSession(t, statsRoot(t, fullStats(), steady(11, true)), rangeBaseline().obj())
	out := compareLive(t, cs)
	if !strings.HasPrefix(out, "BASELINE shop/web-v1, approved by bob.") || !strings.Contains(out, "No differences.") {
		t.Errorf("want the baseline web-v1 and no differences:\n%s", out)
	}
	for name, want := range map[string]string{
		"build":       "same: go:aaaa",
		"mapped":      "not compared: a stats result copies only the executable",
		"exec memory": "not compared: a stats result has no count of executable memory",
		"threads":     "same: 11 samples from 20 to 20, expected 6 to 60",
		"rss":         "same: 11 samples from 100 to 100 MiB, expected 0 to 360 MiB",
		"files":       "same: 11 samples from 15 to 15, expected 5 to 30",
	} {
		if got := item(out, name); got != want {
			t.Errorf("%s: %q, want %q:\n%s", name, got, want, out)
		}
	}
}

// TestLiveCardsBaseline: BL6 criterion 2. The stats, stacks, and core cards from get_live
// have the BASELINE section. A ping card has none. TestBaselineHotFunctions has the profile card.
func TestLiveCardsBaseline(t *testing.T) {
	samples := steady(11, true)
	samples[4].Threads = 212
	root := statsRoot(t, fullStats(), samples)
	const pingID = "1796731141-0c09f38d-c8b7-4181-a171-d6c586e4bae9"
	writeLive(t, root, pingID, "ping", "node a, 9 processes")
	cs := liveBlSession(t, root, rangeBaseline().obj())
	card, isErr := call(t, cs, "get_live", map[string]any{"id": liveID})
	if isErr {
		t.Fatalf("get_live: %s", card)
	}
	lines := section(card)
	if len(lines) == 0 || !strings.HasPrefix(card, "STATS  web") {
		t.Fatalf("no BASELINE section on the stats card:\n%s", card)
	}
	if !strings.Contains(lines[0], "BASELINE shop/web-v1, approved by bob. 1 of 4 items differ, 2 not compared") ||
		!strings.Contains(lines[0], "Each line is a hint, not a verdict.") {
		t.Errorf("head line %q", lines[0])
	}
	if got := hints(strings.Join(lines, "\n")); !slices.Equal(got, []string{"threads config"}) {
		t.Errorf("hints %q, want threads config:\n%s", got, card)
	}
	ping, _ := call(t, cs, "get_live", map[string]any{"id": pingID})
	if strings.Contains(ping, "BASELINE") {
		t.Errorf("a ping card has a BASELINE section:\n%s", ping)
	}

	for i, kind := range []string{"stacks", "core"} {
		id := fmt.Sprintf("179673115%d-0c09f38d-c8b7-4181-a171-d6c586e4bae9", i)
		m := liveStacks(kind)
		m.Mapped = append(m.Mapped, analyse.Mapped{Path: "/tmp/.cache/libhook.so", ID: "sha256:" + strings.Repeat("c", 64)})
		writeStacks(t, root, id, m)
	}
	cs = liveBlSession(t, root, rangeBaseline().obj())
	for i, kind := range []string{"stacks", "core"} {
		id := fmt.Sprintf("179673115%d-0c09f38d-c8b7-4181-a171-d6c586e4bae9", i)
		card, isErr := call(t, cs, "get_live", map[string]any{"id": id})
		if isErr {
			t.Fatalf("get_live %s: %s", kind, card)
		}
		lines := section(card)
		if len(lines) == 0 {
			t.Errorf("no BASELINE section on the %s card:\n%s", kind, card)
			continue
		}
		if want := "BASELINE shop/web-v1, approved by bob. 1 of 3 items differ, 3 not compared."; !strings.HasPrefix(lines[0], want) {
			t.Errorf("%s: head line %q, want %q", kind, lines[0], want)
		}
		if got := hints(strings.Join(lines, "\n")); !slices.Equal(got, []string{"mapped unknown"}) {
			t.Errorf("%s: hints %q, want mapped unknown:\n%s", kind, got, card)
		}
		// The section stays inside the text block of the card.
		if !strings.HasSuffix(card, "```\n") || strings.Index(card, "BASELINE") > strings.LastIndex(card, "```") {
			t.Errorf("%s: the section is not inside the text block:\n%s", kind, card)
		}
	}
}

// stacksFix is the meta.json of a stacks or a core result, as the Job writes it.
type stacksFix struct {
	statsFix
	Mapped     []analyse.Mapped    `json:"mapped,omitempty"`
	MappedMore int                 `json:"mapped_more,omitempty"`
	ExecMemory *analyse.ExecMemory `json:"exec_memory,omitempty"`
}

// liveStacks is a stacks or a core result of the Deployment web that equals baseBaseline.
func liveStacks(kind string) stacksFix {
	m := stacksFix{statsFix: fullStats(), Mapped: baseCrash().Mapped, ExecMemory: &analyse.ExecMemory{}}
	m.Kind = kind
	return m
}

// TestCompareBaselineMappedCut: a stacks or a core result whose list stops at 512 does
// not give the files after the cut as missing. They are not compared, with the cause.
// A new file in the list is still a difference (issue 144).
func TestCompareBaselineMappedCut(t *testing.T) {
	for _, kind := range []string{"stacks", "core"} {
		root := t.TempDir()
		m := liveStacks(kind)
		m.Mapped, m.MappedMore = m.Mapped[:1], 1 // libc.so.6 is after the cut
		writeStacks(t, root, liveID, m)
		out := compareLive(t, liveBlSession(t, root, rangeBaseline().obj()))
		want := "not compared: 1 file of the process is not in the list, which stops at 512 mapped files, and 1 file of the baseline is not in it"
		if strings.Contains(out, "missing") || !strings.Contains(out, want) || !strings.Contains(out, "No differences.") {
			t.Errorf("%s: want no missing file and %q:\n%s", kind, want, out)
		}
		m.Mapped = append(m.Mapped, analyse.Mapped{Path: "/usr/lib/libnew.so", ID: "gnu:55"})
		writeStacks(t, root, liveID, m)
		out = compareLive(t, liveBlSession(t, root, rangeBaseline().obj()))
		if !strings.Contains(out, "new /usr/lib/libnew.so") || strings.Contains(out, "missing") || !strings.Contains(out, want) {
			t.Errorf("%s: a new file in a cut list: want the new file, no missing file, and %q:\n%s", kind, want, out)
		}
	}
	// Every file of the baseline is in the list, and 90 files of the process are not. The
	// mapped line is no plain "same", and a line says what is not compared.
	for _, kind := range []string{"stacks", "core"} {
		root := t.TempDir()
		m := liveStacks(kind)
		m.MappedMore = 90
		writeStacks(t, root, liveID, m)
		out := compareLive(t, liveBlSession(t, root, rangeBaseline().obj()))
		want := "mapped cut   not compared: 90 files of the process are not in the list, which stops at 512 mapped files\n"
		if got := item(out, "mapped"); got == "same: 2 files" || !strings.HasPrefix(got, "same") || !strings.Contains(out, want) {
			t.Errorf("%s: mapped %q, want no plain \"same: 2 files\", and %q:\n%s", kind, got, want, out)
		}
	}
	// With no cut, the same list gives the file as missing.
	root := t.TempDir()
	m := liveStacks("stacks")
	m.Mapped = m.Mapped[:1]
	writeStacks(t, root, liveID, m)
	if out := compareLive(t, liveBlSession(t, root, rangeBaseline().obj())); !strings.Contains(out, "missing /lib/libc.so.6") {
		t.Errorf("no cut: want the missing file:\n%s", out)
	}
}

// writeStacks writes the meta.json and the card of a stacks or a core result.
func writeStacks(t *testing.T, root, id string, m stacksFix) {
	t.Helper()
	dir := filepath.Join(root, "live", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	card := "# corectx snapshot card\n\n```text\nSNAPSHOT stacks of web (go)\nPAUSE    12 ms\n```\n"
	if m.Kind == "core" {
		card = "# corectx core card\n\n```text\nCORE     core of web (pid 7)\nPAUSE    80 ms\nSIZE     3.0 MiB\n```\n"
	}
	for name, b := range map[string][]byte{"card.md": []byte(card), "meta.json": meta} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCompareBaselineLiveStacks: BL6 criterion 5. compare_baseline takes the live ID of a
// stacks or a core result, and compares its build, its mapped files, and its executable
// memory, as for a crash. The ranges are not compared: this kind has none.
func TestCompareBaselineLiveStacks(t *testing.T) {
	for _, kind := range []string{"stacks", "core"} {
		root := t.TempDir()
		writeStacks(t, root, liveID, liveStacks(kind))
		out := compareLive(t, liveBlSession(t, root, rangeBaseline().obj()))
		if !strings.Contains(out, "No differences.") {
			t.Errorf("%s: want no differences:\n%s", kind, out)
		}
		for name, want := range map[string]string{
			"build":       "same: go:aaaa",
			"mapped":      "same: 2 files",
			"exec memory": "same: 0 with no file, 0 deleted, 0 memfd",
			"threads":     "not compared: a " + kind + " result has no ranges",
			"rss":         "not compared: a " + kind + " result has no ranges",
			"files":       "not compared: a " + kind + " result has no ranges",
		} {
			if got := item(out, name); got != want {
				t.Errorf("%s: %s: %q, want %q:\n%s", kind, name, got, want, out)
			}
		}

		m := liveStacks(kind)
		m.ExecMemory.NoFile = 2
		m.Mapped = append(m.Mapped, analyse.Mapped{Path: "/lib/libhook.so", ID: "gnu:33"})
		writeStacks(t, root, liveID, m)
		out = compareLive(t, liveBlSession(t, root, rangeBaseline().obj()))
		if got := hints(out); !slices.Equal(got, []string{"exec memory unknown", "mapped unknown"}) {
			t.Errorf("%s: hints %q, want exec memory unknown and mapped unknown:\n%s", kind, got, out)
		}
	}
}

// TestBaselineNotCompared: BL6 criterion 3, and decision 1 of the review. A stats result
// without full names build, mapped files, and open files as "not compared", with the
// reason. With no build ID, the same image digest counts as the same build. Another
// image digest, or no digest, leaves the ranges "not compared".
func TestBaselineNotCompared(t *testing.T) {
	out := compareLive(t, liveBlSession(t, statsRoot(t, noFullStats(), steady(11, false)), rangeBaseline().obj()))
	for name, want := range map[string]string{
		"build":   "not compared: stats reads no executable",
		"mapped":  "not compared: a stats result without full reads no executable",
		"files":   "not compared: a stats result without full counts no open files",
		"threads": "same: 11 samples from 20 to 20, expected 6 to 60",
		"rss":     "same: 11 samples from 100 to 100 MiB, expected 0 to 360 MiB",
	} {
		if got := item(out, name); got != want {
			t.Errorf("same image digest: %s: %q, want %q:\n%s", name, got, want, out)
		}
	}

	for _, tc := range []struct {
		name, image, want string
	}{
		{"another image digest", "docker.io/library/web@" + digB, "not compared: other build"},
		{"no image digest", "", "not compared: no build ID, and no image digest on one side"},
	} {
		m := noFullStats()
		m.ImageID = tc.image
		samples := steady(11, false)
		samples[3].Threads = 500
		out := compareLive(t, liveBlSession(t, statsRoot(t, m, samples), rangeBaseline().obj()))
		for _, name := range []string{"threads", "rss"} {
			if got := item(out, name); got != tc.want {
				t.Errorf("%s: %s: %q, want %q:\n%s", tc.name, name, got, tc.want, out)
			}
		}
		if got := hints(out); slices.Contains(got, "threads config") || slices.Contains(got, "threads unknown") {
			t.Errorf("%s: a threads line: %q", tc.name, got)
		}
	}

	// A stats.json with no samples gives no range, and no panic.
	out = compareLive(t, liveBlSession(t, statsRoot(t, fullStats(), nil), rangeBaseline().obj()))
	for _, name := range []string{"threads", "rss", "files"} {
		if got, want := item(out, name), "not compared: the result has no samples"; got != want {
			t.Errorf("no samples: %s: %q, want %q:\n%s", name, got, want, out)
		}
	}

	// A baseline recorded from stats results only has no mapped files.
	b := rangeBaseline()
	b.Mapped = nil
	const want = "not compared: the baseline has no mapped files"
	out = compareLive(t, liveBlSession(t, statsRoot(t, fullStats(), steady(11, true)), b.obj()))
	if got := item(out, "mapped"); got != want {
		t.Errorf("a stats result, a baseline with no mapped files: mapped %q, want %q:\n%s", got, want, out)
	}
	out = compareOut(t, blSession(t, blRoot(t, rangeCrash()), Options{}, b.obj()))
	if got := item(out, "mapped"); got != want || len(hints(out)) != 0 {
		t.Errorf("a crash, a baseline with no mapped files: mapped %q, hints %q, want %q and none:\n%s", got, hints(out), want, out)
	}
}

// TestBaselineSamples: BL6 criterion 4. Each sample of a stats result is compared with
// the range. The line counts the samples out of range, and shows the highest or the
// lowest value.
func TestBaselineSamples(t *testing.T) {
	samples := steady(60, true)
	samples[10].Threads, samples[20].Threads, samples[30].Threads = 100, 212, 150
	samples[40].Threads, samples[41].Threads = 4, 3
	samples[50].RSSKB = 400 << 10
	samples[5].Files = ptr(31)
	cs := liveBlSession(t, statsRoot(t, fullStats(), samples), rangeBaseline().obj())
	out := compareLive(t, cs)
	for _, want := range []string{
		"threads      expected 6 to 60, 3 of 60 samples above, highest 212, 2 of 60 samples below, lowest 3   config",
		"rss          expected 0 to 360 MiB, 1 of 60 samples above, highest 400 MiB   config",
		"files        expected 5 to 30, 1 of 60 samples above, highest 31   config",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no line %q:\n%s", want, out)
		}
	}
	if got := hints(out); !slices.Equal(got, []string{"threads config", "rss config", "files config"}) {
		t.Errorf("hints %q, want one config line for each range", got)
	}
}

// TestCompareBaselineLiveInputs: BL6 criterion 7. compare_baseline refuses a bad live
// ID, a live ID when live inspection is off, a namespace that differs from meta.json,
// a ping result, and a stats.json over the size limit. A profile result is accepted.
func TestCompareBaselineLiveInputs(t *testing.T) {
	root := statsRoot(t, fullStats(), steady(11, true))
	const profileID = "1796731142-0c09f38d-c8b7-4181-a171-d6c586e4bae9"
	writeLive(t, root, profileID, "profile", "cpu of web")
	const pingID = "1796731145-0c09f38d-c8b7-4181-a171-d6c586e4bae9"
	writeLive(t, root, pingID, "ping", "node a, 9 processes")
	const bigID = "1796731143-0c09f38d-c8b7-4181-a171-d6c586e4bae9"
	writeStats(t, root, bigID, fullStats(), steady(11, true))
	big := append([]byte(`{"samples":[]`), []byte(strings.Repeat(" ", 2<<20)+"}")...)
	if err := os.WriteFile(filepath.Join(root, "live", bigID, "stats.json"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	cs := liveBlSession(t, root, rangeBaseline().obj())
	for _, tc := range []struct {
		ns, id, want string
	}{
		{"shop", strings.ToUpper(liveID), "bad crash ID or live ID"},
		{"shop", liveID + "/../x", "bad crash ID or live ID"},
		{"shop", "1796731140-0c09f38d", "bad crash ID or live ID"},
		{"other", liveID, "differs from the namespace of live result " + liveID},
		{"Shop", liveID, "bad namespace"},
		{"shop", pingID, "compare_baseline takes crash IDs and live results of the kinds stats, stacks, core, and profile. Live result " + pingID + " is a ping result."},
		{"shop", bigID, "stats.json is over"},
		{"shop", "1796731144-0c09f38d-c8b7-4181-a171-d6c586e4bae9", "meta.json"},
	} {
		out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": tc.ns, "id": tc.id})
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("namespace %q, id %q: error %t, want %q:\n%s", tc.ns, tc.id, isErr, tc.want, out)
		}
	}

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "compare_baseline" {
			continue
		}
		if !strings.Contains(tool.Description, "one stats, stacks, or core result") || !strings.Contains(tool.Description, "profile") || !strings.Contains(tool.Description, "ping") {
			t.Errorf("the description must name profile results and say that a ping result is refused: %q", tool.Description)
		}
	}
	if out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": "shop", "id": profileID}); isErr {
		t.Errorf("a profile result is refused: %s", out)
	}

	off := blSession(t, root, Options{}, rangeBaseline().obj())
	out, isErr := call(t, off, "compare_baseline", map[string]any{"namespace": "shop", "id": liveID})
	if !isErr || !strings.Contains(out, "live results need live.enabled") {
		t.Errorf("a live ID with live inspection off: error %t:\n%s", isErr, out)
	}
}
