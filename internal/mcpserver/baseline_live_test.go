package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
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

// TestLiveCardsBaseline: BL6 criterion 2, the stats part. The stats card from get_live has
// the BASELINE section. A ping card has none.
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
// another kind than stats, and a stats.json over the size limit.
func TestCompareBaselineLiveInputs(t *testing.T) {
	root := statsRoot(t, fullStats(), steady(11, true))
	const stacksID = "1796731142-0c09f38d-c8b7-4181-a171-d6c586e4bae9"
	writeLive(t, root, stacksID, "stacks", "web: 3 threads")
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
		{"shop", stacksID, "a stacks result"},
		{"shop", bigID, "stats.json is over"},
		{"shop", "1796731144-0c09f38d-c8b7-4181-a171-d6c586e4bae9", "meta.json"},
	} {
		out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": tc.ns, "id": tc.id})
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("namespace %q, id %q: error %t, want %q:\n%s", tc.ns, tc.id, isErr, tc.want, out)
		}
	}

	off := blSession(t, root, Options{}, rangeBaseline().obj())
	out, isErr := call(t, off, "compare_baseline", map[string]any{"namespace": "shop", "id": liveID})
	if !isErr || !strings.Contains(out, "live results need live.enabled") {
		t.Errorf("a live ID with live inspection off: error %t:\n%s", isErr, out)
	}
}
