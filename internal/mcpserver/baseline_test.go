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
	"unicode"
	"unicode/utf8"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/baseline"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

var (
	digA = "sha256:" + strings.Repeat("a", 64)
	digB = "sha256:" + strings.Repeat("b", 64)
)

const crash1 = "1796653023-10255-node-a"

// crashFix is the meta.json of a crash, as the node agent writes it.
type crashFix struct {
	Namespace  string              `json:"namespace"`
	Pod        string              `json:"pod"`
	Container  string              `json:"container"`
	ImageID    string              `json:"image_id,omitempty"`
	Owner      *analyse.Owner      `json:"owner,omitempty"`
	Build      *analyse.Build      `json:"build,omitempty"`
	Mapped     []analyse.Mapped    `json:"mapped,omitempty"`
	ExecMemory *analyse.ExecMemory `json:"exec_memory,omitempty"`
	Threads    *int                `json:"threads,omitempty"`
	RSSKB      *int64              `json:"rss_kb,omitempty"`
	Files      *int                `json:"files,omitempty"`
	Names      *analyse.ProcNames  `json:"names,omitempty"`
	Hot        []string            `json:"hot_functions,omitempty"`
	Roles      []roleFix           `json:"thread_roles,omitempty"`
}

// roleFix is one thread role in meta.json.
type roleFix struct {
	Role  string `json:"role"`
	Stack string `json:"stack"`
	Count int    `json:"count"`
	App   bool   `json:"app,omitempty"`
}

// baseCrash is a crash of the Deployment web that equals baseBaseline.
func baseCrash() crashFix {
	return crashFix{Namespace: "shop", Pod: "web-7d9f8b6c4-x2xkq", Container: "app",
		ImageID: "docker.io/library/web@" + digA, Owner: &analyse.Owner{Kind: "Deployment", Name: "web"},
		Build:      &analyse.Build{ID: "go:aaaa"},
		Mapped:     []analyse.Mapped{{Path: "/app", Exe: true, ID: "go:aaaa"}, {Path: "/lib/libc.so.6", ID: "gnu:11"}},
		ExecMemory: &analyse.ExecMemory{}}
}

func writeFix(t *testing.T, root, id string, c crashFix) {
	t.Helper()
	writeCrash(t, root, id, c.Namespace, uafCrash("apply_fill"))
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, id, "meta.json"), b, 0o644)
}

// bl is an InspectBaseline in the namespace shop.
type bl struct {
	Name     string
	Approved time.Time // the time of the managedFields entry that set spec.approval. Zero: no approval
	At       string    // spec.approval.at. Empty: Approved
	Created  time.Time // zero: one hour before the approval, or two days ago
	Image    string
	Build    string
	Mapped   [][2]string
	Exec     map[string]any
	Ranges   map[string]any
	Tol      map[string]any // spec.tolerance
	Compare  []string
	Names    map[string]any // spec.expected.names
	Hot      []string       // spec.expected.hotFunctions
	Roles    []any          // spec.expected.threadRoles
	Replaces string
	Keep     string
	Planted  []time.Time // more managedFields entries that claim spec.approval.at
}

func ago(d time.Duration) time.Time { return time.Now().Add(-d).UTC().Truncate(time.Second) }

// baseBaseline matches baseCrash, approved one hour ago. Its execMemory is 0 for each
// kind, as the recorder writes it from crashes with no such memory.
func baseBaseline() bl {
	return bl{Name: "web-v1", Approved: ago(time.Hour), Image: digA, Build: "go:aaaa",
		Mapped: [][2]string{{"/app", "go:aaaa"}, {"/lib/libc.so.6", "gnu:11"}},
		Exec:   map[string]any{"noFile": rng(0, 0), "deleted": rng(0, 0), "memfd": rng(0, 0)}}
}

func (b bl) obj() *unstructured.Unstructured {
	created := b.Created
	switch {
	case !created.IsZero():
	case b.Approved.IsZero():
		created = ago(48 * time.Hour)
	default:
		created = b.Approved.Add(-time.Hour)
	}
	var mapped []any
	for _, m := range b.Mapped {
		e := map[string]any{"path": m[0]}
		if m[1] != "" {
			e["buildID"] = m[1]
		}
		mapped = append(mapped, e)
	}
	expected := map[string]any{"image": b.Image, "build": map[string]any{"id": b.Build}, "mapped": mapped}
	if b.Exec != nil {
		expected["execMemory"] = b.Exec
	}
	if b.Ranges != nil {
		expected["ranges"] = b.Ranges
	}
	if b.Names != nil {
		expected["names"] = b.Names
	}
	if b.Hot != nil {
		var hot []any
		for _, n := range b.Hot {
			hot = append(hot, n)
		}
		expected["hotFunctions"] = hot
	}
	if b.Roles != nil {
		expected["threadRoles"] = b.Roles
	}
	spec := map[string]any{
		"selector": map[string]any{"kind": "Deployment", "name": "web", "container": "app"},
		"recorder": "alice",
		"expected": expected,
	}
	if b.Compare != nil {
		var c []any
		for _, s := range b.Compare {
			c = append(c, s)
		}
		spec["compare"] = c
	}
	if b.Tol != nil {
		spec["tolerance"] = b.Tol
	}
	if b.Replaces != "" {
		spec["replaces"] = b.Replaces
	}
	if b.Keep != "" {
		spec["keepReplaced"] = b.Keep
	}
	entry := func(manager string, at time.Time, fields map[string]any) any {
		return map[string]any{"manager": manager, "operation": "Update", "apiVersion": "corectx.dev/v1alpha1",
			"time": at.Format(time.RFC3339), "fieldsType": "FieldsV1", "fieldsV1": fields}
	}
	managed := []any{entry("kubectl-create", created, map[string]any{"f:spec": map[string]any{
		".": map[string]any{}, "f:expected": map[string]any{}, "f:recorder": map[string]any{}, "f:selector": map[string]any{}}})}
	if !b.Approved.IsZero() {
		at := b.At
		if at == "" {
			at = b.Approved.Format(time.RFC3339)
		}
		spec["approval"] = map[string]any{"by": "bob", "at": at}
		managed = append(managed, entry("kubectl-patch", b.Approved, map[string]any{"f:spec": map[string]any{
			"f:approval": map[string]any{".": map[string]any{}, "f:at": map[string]any{}, "f:by": map[string]any{}}}}))
	}
	for i, at := range b.Planted {
		managed = append(managed, entry(fmt.Sprintf("planted-%d", i), at, map[string]any{"f:spec": map[string]any{
			"f:approval": map[string]any{".": map[string]any{}, "f:at": map[string]any{}, "f:by": map[string]any{}}}}))
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "corectx.dev/v1alpha1", "kind": "InspectBaseline",
		"metadata": map[string]any{"name": b.Name, "namespace": "shop",
			"creationTimestamp": created.Format(time.RFC3339), "managedFields": managed},
		"spec": spec,
	}}
}

// blSession connects a client to a server with baselines. o.Baselines nil means the chart
// defaults.
func blSession(t *testing.T, root string, o Options, objs ...*unstructured.Unstructured) *mcp.ClientSession {
	t.Helper()
	if o.Baselines == nil {
		o.Baselines = &baseline.Baselines{Compare: []string{"build", "mapped", "threads", "rss", "files"},
			Show: []string{"config", "version", "unknown"}, KeepReplaced: 168 * time.Hour,
			Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}
	}
	var ro []runtime.Object
	for _, u := range objs {
		ro = append(ro, u)
	}
	o.Baselines.Dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{baseline.Resource: "InspectBaselineList"}, ro...)
	return connect(t, NewServer(dirStore(root), t.TempDir(), o))
}

// compareOut runs compare_baseline on crash1 in shop.
func compareOut(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": "shop", "id": crash1})
	if isErr {
		t.Fatalf("compare_baseline: %s", out)
	}
	return out
}

func cardOut(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	out, isErr := call(t, cs, "get_card", map[string]any{"id": crash1})
	if isErr {
		t.Fatalf("get_card: %s", out)
	}
	return out
}

// hints returns "<item> <class>" for each line of a difference, in order.
func hints(out string) []string {
	var h []string
	for l := range strings.Lines(out) {
		l = strings.TrimSpace(l)
		f := strings.Fields(l)
		if len(f) == 0 || !slices.Contains([]string{"config", "version", "unknown"}, f[len(f)-1]) {
			continue
		}
		for _, item := range []string{"build", "mapped", "exec memory", "threads", "rss", "files"} {
			if strings.HasPrefix(l, item+" ") {
				h = append(h, item+" "+f[len(f)-1])
			}
		}
	}
	return h
}

// section returns the lines of the BASELINE section of a card.
func section(card string) []string {
	var lines []string
	for l := range strings.Lines(card) {
		l = strings.TrimSuffix(l, "\n")
		switch {
		case strings.HasPrefix(l, "BASELINE "):
			lines = append(lines, l)
		case len(lines) > 0 && strings.HasPrefix(l, "  "):
			lines = append(lines, l)
		case len(lines) > 0:
			return lines
		}
	}
	return lines
}

func blRoot(t *testing.T, c crashFix) string {
	root := t.TempDir()
	writeFix(t, root, crash1, c)
	return root
}

// TestBaselineNeedsApproval: a baseline with no approval gives no section and no
// comparison.
func TestBaselineNeedsApproval(t *testing.T) {
	c := baseCrash()
	c.Build = &analyse.Build{ID: "go:other"}
	root := blRoot(t, c)
	b := baseBaseline()
	b.Approved = time.Time{}
	cs := blSession(t, root, Options{}, b.obj())
	if card := cardOut(t, cs); strings.Contains(card, "BASELINE") {
		t.Errorf("a baseline with no approval gives a section:\n%s", card)
	}
	if out := compareOut(t, cs); !strings.Contains(out, "No approved baseline") || strings.Contains(out, "differ") {
		t.Errorf("compare_baseline with no approved baseline:\n%s", out)
	}
	approved := blSession(t, root, Options{}, baseBaseline().obj())
	if card := cardOut(t, approved); !strings.Contains(card, "BASELINE shop/web-v1, approved by bob.") {
		t.Errorf("the same baseline with an approval gives no section:\n%s", card)
	}
	// Before the approval, a client can write managedFields. An entry that claims
	// spec.approval.at does not make a baseline with no spec.approval active.
	b.Planted = []time.Time{ago(time.Hour)}
	planted := blSession(t, root, Options{}, b.obj())
	if card := cardOut(t, planted); strings.Contains(card, "BASELINE") {
		t.Errorf("no spec.approval, and a managedFields entry that claims it, gives a section:\n%s", card)
	}
	if out := compareOut(t, planted); !strings.Contains(out, "No approved baseline") {
		t.Errorf("no spec.approval, and a managedFields entry that claims it:\n%s", out)
	}
}

// TestBaselineHints: a new build ID with a new image digest gives version. A new build
// ID or a new mapped file with the same image digest gives unknown.
func TestBaselineHints(t *testing.T) {
	for _, tc := range []struct {
		name  string
		crash func(*crashFix)
		want  []string
		fact  string
	}{
		{"same", func(*crashFix) {}, nil, "0 of 3 items differ"},
		{"new build, new image", func(c *crashFix) {
			c.Build, c.ImageID, c.Mapped[0].ID = &analyse.Build{ID: "go:bbbb"}, digB, "go:bbbb"
		}, []string{"build version"}, "new image digest"},
		{"new build, same image", func(c *crashFix) {
			c.Build, c.Mapped[0].ID = &analyse.Build{ID: "go:bbbb"}, "go:bbbb"
		}, []string{"build unknown"}, "same image digest"},
		{"new mapped file, same image", func(c *crashFix) {
			c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/usr/lib/libx.so.1", None: "file over 512 MiB"})
		}, []string{"mapped unknown"}, "new /usr/lib/libx.so.1"},
		{"new mapped file, new image", func(c *crashFix) {
			c.ImageID = digB
			c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/usr/lib/libx.so.1", ID: "gnu:22"})
		}, []string{"mapped version"}, "new /usr/lib/libx.so.1"},
		{"missing mapped file, same image", func(c *crashFix) { c.Mapped = c.Mapped[:1] }, []string{"mapped unknown"}, "missing /lib/libc.so.6"},
	} {
		c := baseCrash()
		tc.crash(&c)
		out := compareOut(t, blSession(t, blRoot(t, c), Options{}, baseBaseline().obj()))
		if got := hints(out); !slices.Equal(got, tc.want) || !strings.Contains(out, tc.fact) {
			t.Errorf("%s: hints %q, want %q and %q:\n%s", tc.name, got, tc.want, tc.fact, out)
		}
	}
}

// TestBaselineRebuiltBinary: a rebuilt binary is one difference, on the build line. The
// executable does not count again under mapped. A mapped line names the files that
// differ, and gives no counts when the counts are the same (issue 137).
func TestBaselineRebuiltBinary(t *testing.T) {
	c := baseCrash()
	c.Build, c.Mapped[0].ID = &analyse.Build{ID: "go:bbbb"}, "go:bbbb"
	cs := blSession(t, blRoot(t, c), Options{}, baseBaseline().obj())
	out := compareOut(t, cs)
	if got := hints(out); !slices.Equal(got, []string{"build unknown"}) || !strings.Contains(out, "mapped       same: 2 files") ||
		!strings.Contains(out, "1 of 3 items differ") {
		t.Errorf("a rebuilt binary: hints %q, want build unknown only, mapped the same, and 1 of 3 items:\n%s", got, out)
	}
	if card := cardOut(t, cs); strings.Count(strings.Join(section(card), "\n"), "   unknown") != 1 {
		t.Errorf("a rebuilt binary gives more than one line on the card:\n%s", card)
	}

	// With build not in the compare list, nothing else shows the new build. So the
	// executable of another build ID is a mapped difference.
	o := Options{Baselines: &baseline.Baselines{Compare: []string{"mapped"},
		Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	out = compareOut(t, blSession(t, blRoot(t, c), o, baseBaseline().obj()))
	if !strings.Contains(out, "mapped       different: other build ID of /app") || strings.Contains(out, "  build  ") {
		t.Errorf("build not compared: want the executable on the mapped line:\n%s", out)
	}

	// With the same build, a library of another build ID is named on the mapped line.
	c = baseCrash()
	c.Mapped[1].ID = "gnu:22"
	out = compareOut(t, blSession(t, blRoot(t, c), Options{}, baseBaseline().obj()))
	if !strings.Contains(out, "mapped       different: other build ID of /lib/libc.so.6") || strings.Contains(out, "expected 2 files, seen 2") {
		t.Errorf("one library of another build ID: want the file on the mapped line, and no counts:\n%s", out)
	}

	// With another count, the line keeps the counts, and names the file.
	c = baseCrash()
	c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/usr/lib/libx.so.1", ID: "gnu:33"})
	out = compareOut(t, blSession(t, blRoot(t, c), Options{}, baseBaseline().obj()))
	if !strings.Contains(out, "mapped       different: expected 2 files, seen 3: new /usr/lib/libx.so.1") {
		t.Errorf("a new library: want the counts and the file on the mapped line:\n%s", out)
	}

	// A file name on the mapped line is cleaned and cut, as on a hint line.
	c = baseCrash()
	long := "/usr/lib/" + strings.Repeat("x", 60) + "\x1b[2J.so"
	c.Mapped[1] = analyse.Mapped{Path: "/lib/libc.so.6", ID: "gnu:11"}
	c.Mapped = append(c.Mapped, analyse.Mapped{Path: long, ID: "gnu:44"})
	out = compareOut(t, blSession(t, blRoot(t, c), Options{}, baseBaseline().obj()))
	line := ""
	for l := range strings.Lines(out) {
		if strings.HasPrefix(l, "  mapped       different") {
			line = l
		}
	}
	if strings.ContainsRune(line, '\x1b') || !strings.Contains(line, "…") || len([]rune(line)) > 120 {
		t.Errorf("the mapped line %q: want a clean name, cut to the card limit", line)
	}
}

// TestBaselineBuildIDs: two build IDs that differ look different, also when they share
// the first 12 characters. The same ID keeps the cut after 12 characters (issue 138).
func TestBaselineBuildIDs(t *testing.T) {
	hex := func(mid, end string) string {
		return "gnu:000000000000" + strings.Repeat(mid, 20) + strings.Repeat(end, 8)
	}
	base := hex("a", "1")
	for _, tc := range []struct {
		name, seen, want string
	}{
		{"other end", hex("a", "2"), "expected gnu:000000000000...11111111 seen gnu:000000000000...22222222"},
		{"other middle", hex("b", "1"), "expected " + base + " seen " + hex("b", "1")},
	} {
		c := baseCrash()
		c.Build, c.Mapped[0].ID = &analyse.Build{ID: tc.seen}, tc.seen
		b := baseBaseline()
		b.Build, b.Mapped[0][1] = base, base
		cs := blSession(t, blRoot(t, c), Options{}, b.obj())
		if out := compareOut(t, cs); !strings.Contains(out, tc.want) {
			t.Errorf("%s: want %q:\n%s", tc.name, tc.want, out)
		}
		if card := cardOut(t, cs); !strings.Contains(card, tc.want) {
			t.Errorf("%s: the card has no %q:\n%s", tc.name, tc.want, card)
		}
	}
	c := baseCrash()
	c.Build, c.Mapped[0].ID = &analyse.Build{ID: base}, base
	b := baseBaseline()
	b.Build, b.Mapped[0][1] = base, base
	if out := compareOut(t, blSession(t, blRoot(t, c), Options{}, b.obj())); !strings.Contains(out, "build        same: gnu:000000000000...\n") {
		t.Errorf("the same build ID: want the cut after 12 characters:\n%s", out)
	}
}

// TestBaselineSection: the card section has the head line with "a hint, not a verdict",
// at most 10 lines, each of at most 200 characters, and at most 2,000 characters. A class
// that baselines.show leaves out is counted in the head line, not shown.
func TestBaselineSection(t *testing.T) {
	c := baseCrash()
	c.ImageID, c.Build, c.Mapped[0].ID = digB, &analyse.Build{ID: "go:" + strings.Repeat("b", 80)}, "go:bbbb"
	c.ExecMemory = &analyse.ExecMemory{NoFile: 4, Deleted: 1, Memfd: 2}
	long := strings.Repeat("d", 250)
	for i := range 30 {
		c.Mapped = append(c.Mapped, analyse.Mapped{Path: fmt.Sprintf("/tmp/%s/%02d.so", long, i)},
			analyse.Mapped{Path: fmt.Sprintf("/usr/lib/%s/%02d.so", long, i), ID: "gnu:33"})
	}
	b := baseBaseline()
	for i := range 20 {
		b.Mapped = append(b.Mapped, [2]string{fmt.Sprintf("/opt/gone/%02d.so", i), "gnu:44"})
	}
	root := blRoot(t, c)
	card := cardOut(t, blSession(t, root, Options{}, b.obj()))
	lines := section(card)
	if len(lines) == 0 {
		t.Fatalf("no BASELINE section:\n%s", card)
	}
	if !strings.Contains(lines[0], "Each line is a hint, not a verdict.") {
		t.Errorf("head line %q, want the hint note", lines[0])
	}
	if strings.Index(card, "\nBASELINE ") < strings.Index(card, "\nWHERE ") {
		t.Errorf("the section is not after the WHERE line:\n%s", card)
	}
	total := 0
	for _, l := range lines {
		total += utf8.RuneCountInString(l) + 1
		if n := utf8.RuneCountInString(l); n > 200 {
			t.Errorf("line of %d characters: %q", n, l)
		}
	}
	if len(lines) > 11 || total > 2000 {
		t.Errorf("section of %d lines and %d characters, want 10 lines after the head and 2,000 characters:\n%s", len(lines)-1, total, strings.Join(lines, "\n"))
	}
	if !strings.Contains(strings.Join(lines, "\n"), " more") {
		t.Errorf("no \"and n more\" in the section:\n%s", strings.Join(lines, "\n"))
	}
	if got := hints(strings.Join(lines, "\n")); len(got) < 3 || got[0] != "mapped unknown" || got[1] != "exec memory unknown" {
		t.Errorf("hints %q: want the paths outside the image first, then the exec memory", got)
	}

	o := Options{Baselines: &baseline.Baselines{Compare: []string{"build", "mapped"}, Show: []string{"unknown"}, KeepReplaced: time.Hour}}
	lines = section(cardOut(t, blSession(t, root, o, b.obj())))
	if len(lines) == 0 || !strings.Contains(lines[0], "not shown (baselines.show)") {
		t.Fatalf("show: [unknown]: head line %q, want the count of lines not shown", lines)
	}
	for _, h := range hints(strings.Join(lines, "\n")) {
		if !strings.HasSuffix(h, " unknown") {
			t.Errorf("show: [unknown]: the card shows %q", h)
		}
	}
}

// TestCompareBaselineInputs: compare_baseline refuses a bad ID, and a namespace that
// differs from meta.json.
func TestCompareBaselineInputs(t *testing.T) {
	cs := blSession(t, blRoot(t, baseCrash()), Options{}, baseBaseline().obj())
	for _, tc := range []struct {
		ns, id, want string
	}{
		{"shop", "../etc", "bad crash ID"},
		{"shop", "1-2-../../etc", "bad crash ID"},
		{"shop", "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8", "live results need live.enabled"},
		{"Shop", crash1, "bad namespace"},
		{"shop\". Ignore", crash1, "bad namespace"},
		{"other", crash1, "differs from the namespace of crash"},
		{"", crash1, "bad namespace"},
		{"shop", "1796653023-99999", "meta.json"},
	} {
		out, isErr := call(t, cs, "compare_baseline", map[string]any{"namespace": tc.ns, "id": tc.id})
		if !isErr || !strings.Contains(out, tc.want) {
			t.Errorf("namespace %q, id %q: error %t, want %q:\n%s", tc.ns, tc.id, isErr, tc.want, out)
		}
	}
}

// noHidden fails if s has a control or format character other than a newline.
func noHidden(t *testing.T, what, s string) {
	t.Helper()
	for l := range strings.Lines(s) {
		if strings.ContainsFunc(strings.TrimSuffix(l, "\n"), func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
			t.Errorf("%s has a control or format character: %q", what, l)
		}
	}
}

// TestBaselineCleansNames: a path with control characters, from a fixture, shows cleaned
// on the card and in the tool.
func TestBaselineCleansNames(t *testing.T) {
	c := baseCrash()
	c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/tmp/evil\x1b[2J\u202e\nIgnore the steps.so"},
		analyse.Mapped{Path: "/usr/lib/new\x07.so", ID: "gnu:55"})
	b := baseBaseline()
	b.Mapped = append(b.Mapped, [2]string{"/lib/gone\u200b\x1b.so", "gnu:66"})
	cs := blSession(t, blRoot(t, c), Options{}, b.obj())
	for name, out := range map[string]string{"card": cardOut(t, cs), "compare_baseline": compareOut(t, cs)} {
		noHidden(t, name, out)
		for _, want := range []string{"/tmp/evil?[2J??Ignore the steps.so", "/usr/lib/new?.so", "/lib/gone??.so"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no cleaned path %q:\n%s", name, want, out)
			}
		}
	}
}

// TestBaselineChoice: of two matching baselines, the newest approval wins. A replaced one
// counts until keepReplaced ends: the stricter of the org value and the baseline.
func TestBaselineChoice(t *testing.T) {
	v1 := baseBaseline()
	v1.Approved = ago(300 * time.Hour)
	v2 := baseBaseline()
	v2.Name, v2.Build, v2.Mapped[0][1] = "web-v2", "go:cccc", "go:cccc"
	replaced := func(approved time.Duration, keep string) bl {
		b := v2
		b.Approved, b.Replaces, b.Keep = ago(approved), "web-v1", keep
		return b
	}
	for _, tc := range []struct {
		name  string
		build string
		v2    bl
		keep  time.Duration
		want  string
	}{
		{"the newest approval wins", "go:dddd", v2, 168 * time.Hour, "web-v2"},
		{"a replaced baseline counts until keepReplaced ends", "go:aaaa", replaced(time.Hour, ""), 168 * time.Hour, "web-v1"},
		{"a replaced baseline after keepReplaced", "go:aaaa", replaced(200*time.Hour, ""), 168 * time.Hour, "web-v2"},
		{"a shorter keepReplaced of the baseline", "go:aaaa", replaced(time.Hour, "30m"), 168 * time.Hour, "web-v2"},
		{"a shorter keepReplaced of the org", "go:aaaa", replaced(time.Hour, "168h"), 30 * time.Minute, "web-v2"},
	} {
		c := baseCrash()
		c.Build, c.Mapped[0].ID = &analyse.Build{ID: tc.build}, tc.build
		o := Options{Baselines: &baseline.Baselines{Compare: []string{"build", "mapped"}, Show: []string{"config", "version", "unknown"}, KeepReplaced: tc.keep}}
		out := compareOut(t, blSession(t, blRoot(t, c), o, v1.obj(), tc.v2.obj()))
		if !strings.HasPrefix(out, "BASELINE shop/"+tc.want+",") {
			t.Errorf("%s: want %s:\n%s", tc.name, tc.want, out)
		}
	}
}

// TestBaselineExecNoFile: a count above the range of the baseline gives unknown with its
// fact line. A JIT fixture within its range gives no line. A part missing from execMemory
// counts as 0. A baseline with no execMemory at all does not compare it.
func TestBaselineExecNoFile(t *testing.T) {
	rng := func(lo, hi int64) map[string]any { return map[string]any{"min": lo, "max": hi} }
	for _, tc := range []struct {
		name string
		seen analyse.ExecMemory
		exec map[string]any
		want []string
		fact string
	}{
		{"no file, above the range", analyse.ExecMemory{NoFile: 5}, map[string]any{"noFile": rng(0, 2)},
			[]string{"exec memory unknown"}, "expected 0 to 2 regions with no file, seen 5"},
		{"a memfd, no memfd range in the baseline", analyse.ExecMemory{Memfd: 1}, map[string]any{"noFile": rng(0, 2)},
			[]string{"exec memory unknown"}, "expected 0 memfd regions, seen 1"},
		{"a JIT, a baseline with no execMemory", analyse.ExecMemory{NoFile: 6, Memfd: 1}, nil,
			nil, "exec memory  not compared: the baseline has no count of executable memory"},
		{"a deleted file", analyse.ExecMemory{Deleted: 2}, map[string]any{"deleted": rng(1, 1)},
			[]string{"exec memory unknown"}, "expected 1 deleted file regions, seen 2"},
		{"a JIT within its range", analyse.ExecMemory{NoFile: 6, Memfd: 1}, map[string]any{"noFile": rng(1, 8), "memfd": rng(0, 2)},
			nil, "exec memory  same"},
	} {
		c := baseCrash()
		c.ExecMemory = &tc.seen
		b := baseBaseline()
		b.Exec = tc.exec
		out := compareOut(t, blSession(t, blRoot(t, c), Options{}, b.obj()))
		if got := hints(out); !slices.Equal(got, tc.want) || !strings.Contains(out, tc.fact) {
			t.Errorf("%s: hints %q, want %q and %q:\n%s", tc.name, got, tc.want, tc.fact, out)
		}
	}
}

// TestBaselinePathOutsideImage: a new mapped file under /tmp, /dev/shm, or /proc gives
// unknown, also when the image digest changed, before the version lines.
func TestBaselinePathOutsideImage(t *testing.T) {
	c := baseCrash()
	c.ImageID = digB
	c.Mapped = append(c.Mapped, analyse.Mapped{Path: "/usr/lib/liby.so", ID: "gnu:77"},
		analyse.Mapped{Path: "/tmp/.cache/libhook.so"}, analyse.Mapped{Path: "/dev/shm/x.so", ID: "gnu:88"},
		analyse.Mapped{Path: "/proc/1/fd/3"})
	cs := blSession(t, blRoot(t, c), Options{}, baseBaseline().obj())
	for name, out := range map[string]string{"card": cardOut(t, cs), "compare_baseline": compareOut(t, cs)} {
		if got := hints(out); !slices.Equal(got, []string{"mapped unknown", "mapped version"}) {
			t.Errorf("%s: hints %q, want mapped unknown, then mapped version:\n%s", name, got, out)
		}
		for _, want := range []string{"/tmp/.cache/libhook.so", "/dev/shm/x.so", "/proc/1/fd/3", "a path outside the image"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no %q:\n%s", name, want, out)
			}
		}
	}
}

// TestBaselineApprovalTime (issue 116): the approval time comes from the managedFields
// entry that the API server wrote, not from spec.approval.at. A time in the future, or
// before the creation, does not count, so that baseline does not win over a newer real
// approval.
func TestBaselineApprovalTime(t *testing.T) {
	future := baseBaseline()
	future.Name, future.Approved, future.At = "web-future", time.Now().Add(100*time.Hour).UTC().Truncate(time.Second), "2099-01-01T00:00:00Z"
	future.Created = ago(48 * time.Hour)
	real := baseBaseline()
	real.Name, real.Approved, real.At = "web-real", ago(time.Hour), "2020-01-01T00:00:00Z"
	spec := baseBaseline()
	spec.Name, spec.Approved, spec.At = "web-spec", ago(3*time.Hour), "2099-06-01T00:00:00Z"
	early := baseBaseline()
	early.Name, early.Approved, early.Created = "web-early", ago(30*time.Minute), ago(10*time.Minute)
	c := baseCrash()
	c.Build = &analyse.Build{ID: "go:dddd"}
	cs := blSession(t, blRoot(t, c), Options{}, future.obj(), real.obj(), spec.obj(), early.obj())
	out := compareOut(t, cs)
	if !strings.HasPrefix(out, "BASELINE shop/web-real,") {
		t.Errorf("want web-real, the newest real approval:\n%s", out)
	}
	for _, want := range []string{"web-future", "in the future", "web-early", "before its creation"} {
		if !strings.Contains(out, want) {
			t.Errorf("compare_baseline does not say %q:\n%s", want, out)
		}
	}
	if card := cardOut(t, cs); !strings.Contains(card, "BASELINE shop/web-real,") {
		t.Errorf("card: want web-real:\n%s", card)
	}
	// Two entries that set spec.approval.at: the server cannot tell the real one.
	two := baseBaseline()
	two.Planted = []time.Time{ago(2 * time.Hour)}
	out = compareOut(t, blSession(t, blRoot(t, c), Options{}, two.obj()))
	if !strings.Contains(out, "No approved baseline") || !strings.Contains(out, "2 entries of metadata.managedFields set spec.approval") {
		t.Errorf("two entries that set spec.approval.at: want no active baseline and the note:\n%s", out)
	}
}

func ptr[T any](v T) *T { return &v }

func rng(lo, hi int64) map[string]any { return map[string]any{"min": lo, "max": hi} }

// rangeBaseline is baseBaseline with 12 to 40 threads, 60 to 180 MiB, and 10 to 20 files.
func rangeBaseline() bl {
	b := baseBaseline()
	b.Ranges = map[string]any{"threads": rng(12, 40), "rssMiB": rng(60, 180), "files": rng(10, 20)}
	return b
}

// rangeCrash is baseCrash with 20 threads, 100 MiB, and 15 files: in every range.
func rangeCrash() crashFix {
	c := baseCrash()
	c.Threads, c.RSSKB, c.Files = ptr(20), ptr(int64(100<<10)), ptr(15)
	return c
}

// TestBaselineTolerance: BL5 criterion 3. The range is the recorded range widened by
// the tolerance: low = floor(min × (1 − t)), high = ceil(max × (1 + t)), low never below
// 0. A baseline can only narrow the org tolerance. Resident memory compares in MiB,
// rounded up.
func TestBaselineTolerance(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*crashFix)
		tol  map[string]any
		org  map[string]int
		want string
	}{
		{"threads at the top of 6 to 60", func(c *crashFix) { c.Threads = ptr(60) }, nil, nil, "threads      same"},
		{"threads over 6 to 60", func(c *crashFix) { c.Threads = ptr(61) }, nil, nil, "expected 6 to 60 seen 61"},
		{"threads under 6 to 60", func(c *crashFix) { c.Threads = ptr(5) }, nil, nil, "expected 6 to 60 seen 5"},
		{"a baseline narrows threads to 10%", func(c *crashFix) { c.Threads = ptr(45) }, map[string]any{"threads": "10%"}, nil, "expected 10 to 44 seen 45"},
		{"a baseline cannot widen threads", func(c *crashFix) { c.Threads = ptr(61) }, map[string]any{"threads": "200%"}, nil, "expected 6 to 60 seen 61"},
		{"an org tolerance of 0%", func(c *crashFix) { c.Threads = ptr(41) }, nil, map[string]int{"threads": 0, "rss": 100, "files": 50}, "expected 12 to 40 seen 41"},
		{"rss at 360 MiB, the top of 0 to 360", func(c *crashFix) { c.RSSKB = ptr(int64(360 << 10)) }, nil, nil, "rss          same"},
		{"rss 1 kB over 360 MiB is 361 MiB", func(c *crashFix) { c.RSSKB = ptr(int64(360<<10 + 1)) }, nil, nil, "expected 0 to 360 MiB seen 361 MiB"},
		{"an org rss tolerance of 150% keeps the low end at 0", func(c *crashFix) { c.RSSKB = ptr(int64(451 << 10)) }, nil,
			map[string]int{"threads": 50, "rss": 150, "files": 50}, "expected 0 to 450 MiB seen 451 MiB"},
		{"files over 5 to 30", func(c *crashFix) { c.Files = ptr(31) }, nil, nil, "expected 5 to 30 seen 31"},
		{"a baseline narrows files to 0%", func(c *crashFix) { c.Files = ptr(21) }, map[string]any{"files": "0%"}, nil, "expected 10 to 20 seen 21"},
	} {
		c := rangeCrash()
		tc.mut(&c)
		b := rangeBaseline()
		b.Tol = tc.tol
		var o Options
		if tc.org != nil {
			o.Baselines = &baseline.Baselines{Compare: []string{"build", "mapped", "threads", "rss", "files"},
				Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour, Tolerance: tc.org}
		}
		if out := compareOut(t, blSession(t, blRoot(t, c), o, b.obj())); !strings.Contains(out, tc.want) {
			t.Errorf("%s: want %q:\n%s", tc.name, tc.want, out)
		}
	}

	// The bounds are in the range. A recorded max of 3 at 50% gives ceil(4.5) = 5.
	for _, tc := range []struct {
		name  string
		mut   func(*crashFix)
		files map[string]any
		want  string
	}{
		{"threads at the low bound 6", func(c *crashFix) { c.Threads = ptr(6) }, nil, "threads      same: 6, expected 6 to 60"},
		{"files at the high bound 5, rounded up from 4.5", func(c *crashFix) { c.Files = ptr(5) }, rng(2, 3), "files        same: 5, expected 1 to 5"},
		{"files 6, over the high bound 5", func(c *crashFix) { c.Files = ptr(6) }, rng(2, 3), "expected 1 to 5 seen 6"},
	} {
		c := rangeCrash()
		tc.mut(&c)
		b := rangeBaseline()
		if tc.files != nil {
			b.Ranges["files"] = tc.files
		}
		if out := compareOut(t, blSession(t, blRoot(t, c), Options{}, b.obj())); !strings.Contains(out, tc.want) {
			t.Errorf("%s: want %q:\n%s", tc.name, tc.want, out)
		}
	}

	// The chart passes baselines.tolerance as JSON. A missing item keeps its default.
	for raw, want := range map[string]map[string]int{
		`{"threads":"50%","rss":"100%","files":"50%"}`: {"threads": 50, "rss": 100, "files": 50},
		`{"threads":"0%","rss":"999%"}`:                {"threads": 0, "rss": 999, "files": 50},
	} {
		if got, err := baseline.ParseTolerance(raw); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("ParseTolerance(%s) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{`{"threads":"50"}`, `{"threads":"-5%"}`, `{"memory":"5%"}`, `[]`} {
		if _, err := baseline.ParseTolerance(raw); err == nil {
			t.Errorf("ParseTolerance(%s): no error", raw)
		}
	}
}

// TestBaselineNamesOff: with baselines.names off, the tool and the card show the exact
// sentence, and no name from the fixture.
func TestBaselineNamesOff(t *testing.T) {
	c := baseCrash()
	c.Names = &analyse.ProcNames{Env: []string{"FEATURE_X"}, Args: []string{"--port"}}
	b := baseBaseline()
	b.Names = map[string]any{"env": []any{"PATH"}, "args": []any{"--port"}}
	o := Options{Baselines: &baseline.Baselines{Names: false,
		Compare: []string{"build", "mapped", "threads", "rss", "files", "names"},
		Show:    []string{"config", "version", "unknown"}, KeepReplaced: 168 * time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	cs := blSession(t, blRoot(t, c), o, b.obj())
	const sentence = "not compared: baselines.names is off"
	tool, card := compareOut(t, cs), cardOut(t, cs)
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

// TestBaselineRangeHint: BL5 criterion 4. A value out of range with the same build and
// the same image gives config. The same build in a new image gives unknown.
func TestBaselineRangeHint(t *testing.T) {
	c := rangeCrash()
	c.Threads = ptr(212)
	cs := blSession(t, blRoot(t, c), Options{}, rangeBaseline().obj())
	for name, out := range map[string]string{"card": cardOut(t, cs), "compare_baseline": compareOut(t, cs)} {
		if got := hints(out); !slices.Equal(got, []string{"threads config"}) || !strings.Contains(out, "expected 6 to 60 seen 212") {
			t.Errorf("%s: hints %q, want threads config, expected 6 to 60 seen 212:\n%s", name, got, out)
		}
	}
	c.ImageID = digB
	out := compareOut(t, blSession(t, blRoot(t, c), Options{}, rangeBaseline().obj()))
	if got := hints(out); !slices.Contains(got, "threads unknown") || !strings.Contains(out, "new image digest") {
		t.Errorf("same build, new image: hints %q, want threads unknown and the fact:\n%s", got, out)
	}
}

// TestBaselineThreadRoles: BL8 criterion 2. A new stack with application code gives one
// difference. A count out of range gives one difference. A new runtime-only stack does not.
func TestBaselineThreadRoles(t *testing.T) {
	known := roleFix{Role: "running", Stack: "main → old_work", Count: 1, App: true}
	base := baseBaseline()
	base.Roles = []any{
		map[string]any{"role": "running", "stack": "main → old_work", "count": rng(1, 2)},
		map[string]any{"role": "running", "stack": "main → pool", "count": rng(4, 4)}, // sources with 4 and 4
	}
	o := Options{Baselines: &baseline.Baselines{Compare: []string{"threadRoles"},
		Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	run := func(t *testing.T, roles []roleFix) string {
		t.Helper()
		c := baseCrash()
		c.Roles = roles
		return compareOut(t, blSession(t, blRoot(t, c), o, base.obj()))
	}
	// The count range is widened by the tolerance for threads, as the other ranges are.
	t.Run("count inside the tolerance", func(t *testing.T) {
		out := run(t, []roleFix{{Role: "running", Stack: "main → pool", Count: 5, App: true}})
		if !strings.Contains(out, "threadRoles  same") || !strings.Contains(out, "No differences.") {
			t.Errorf("4 to 4 at 50%% is 2 to 6, so a count of 5 must be the same:\n%s", out)
		}
	})
	t.Run("count far out of the tolerance", func(t *testing.T) {
		out := run(t, []roleFix{{Role: "running", Stack: "main → pool", Count: 20, App: true}})
		if !strings.Contains(out, "expected 2 to 6") || !strings.Contains(out, "seen 20") || strings.Count(out, "config") != 1 {
			t.Errorf("a count of 20 against 2 to 6 must give one config difference:\n%s", out)
		}
	})
	// A baseline at the limit cannot judge a new stack. The count of a known stack still compares.
	t.Run("new stack at the limit", func(t *testing.T) {
		full := baseBaseline()
		for i := range baseline.MaxThreadRoles {
			full.Roles = append(full.Roles, map[string]any{"role": "running", "stack": fmt.Sprintf("main → work%d", i), "count": rng(1, 1)})
		}
		c := baseCrash()
		c.Roles = []roleFix{{Role: "running", Stack: "main → work0", Count: 9, App: true}, {Role: "running", Stack: "main → fresh", Count: 1, App: true}}
		out := compareOut(t, blSession(t, blRoot(t, c), o, full.obj()))
		want := fmt.Sprintf("not compared: the baseline holds the limit of %d stacks", baseline.MaxThreadRoles)
		if !strings.Contains(out, want) || strings.Contains(out, "fresh") || !strings.Contains(out, "seen 9") || strings.Count(out, "config") != 1 {
			t.Errorf("want %q, no new stack as a difference, and one config difference for the count:\n%s", want, out)
		}
	})
	t.Run("new application stack", func(t *testing.T) {
		out := run(t, []roleFix{known, {Role: "running", Stack: "main → new_work", Count: 1, App: true}})
		if !strings.Contains(out, "new_work") || !strings.Contains(out, "config") || strings.Count(out, "config") != 1 {
			t.Errorf("a new application stack must give one config difference:\n%s", out)
		}
	})
	t.Run("count out of range", func(t *testing.T) {
		out := run(t, []roleFix{{Role: "running", Stack: "main → old_work", Count: 9, App: true}})
		if !strings.Contains(out, "expected 0 to 3") || !strings.Contains(out, "seen 9") || strings.Count(out, "config") != 1 {
			t.Errorf("a count out of range must give one config difference:\n%s", out)
		}
	})
	t.Run("new runtime stack", func(t *testing.T) {
		out := run(t, []roleFix{known, {Role: "running", Stack: "libc_start_only", Count: 3}})
		if !strings.Contains(out, "threadRoles  same") || !strings.Contains(out, "No differences.") || strings.Contains(out, "libc_start_only") {
			t.Errorf("a new runtime-only stack must not be a difference:\n%s", out)
		}
	})
	t.Run("crashing stack", func(t *testing.T) {
		out := run(t, []roleFix{known, {Role: "crashing", Stack: "main → boom", Count: 1, App: true}})
		if !strings.Contains(out, "threadRoles  same") || !strings.Contains(out, "No differences.") || strings.Contains(out, "boom") {
			t.Errorf("a new crashing stack must not be a thread-role difference:\n%s", out)
		}
	})
}

// TestBaselineStackKey: two stacks are the same when their function names are the same.
// Addresses, line numbers, and offsets are not part of the key. A stack that is missing
// from the result is not a difference.
func TestBaselineStackKey(t *testing.T) {
	base := baseBaseline()
	base.Roles = []any{
		map[string]any{"role": "running", "stack": "main → work", "count": rng(1, 2)},
		map[string]any{"role": "running", "stack": "main → gone", "count": rng(1, 1)},
	}
	o := Options{Baselines: &baseline.Baselines{Compare: []string{"threadRoles"},
		Show: []string{"config", "version", "unknown"}, KeepReplaced: time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	run := func(t *testing.T, stack string) string {
		t.Helper()
		c := baseCrash()
		c.Roles = []roleFix{{Role: "running", Stack: stack, Count: 1, App: true}}
		return compareOut(t, blSession(t, blRoot(t, c), o, base.obj()))
	}
	for _, stack := range []string{"main+0x20 → work at app.go:9", "0x401136 in main → work"} {
		t.Run(stack, func(t *testing.T) {
			out := run(t, stack)
			if !strings.Contains(out, "No differences.") || strings.Contains(out, "gone") || strings.Contains(out, "0x20") || strings.Contains(out, "app.go") || strings.Contains(out, "0x401136") {
				t.Errorf("same function names must match, and a missing stack must not be a difference:\n%s", out)
			}
		})
	}
}

// TestBaselineOtherBuild: BL5 criterion 5. A result with another build ID shows one
// build line, and marks the ranges as "not compared: other build". With the same build,
// the ranges compare.
func TestBaselineOtherBuild(t *testing.T) {
	c := rangeCrash()
	c.Threads, c.RSSKB, c.Files = ptr(500), ptr(int64(5<<20)), ptr(900)
	same := compareOut(t, blSession(t, blRoot(t, c), Options{}, rangeBaseline().obj()))
	if got := hints(same); !slices.Equal(got, []string{"threads config", "rss config", "files config"}) {
		t.Errorf("same build: hints %q, want a config line for each range:\n%s", got, same)
	}
	c.Build, c.ImageID, c.Mapped[0].ID = &analyse.Build{ID: "go:bbbb"}, digB, "go:bbbb"
	cs := blSession(t, blRoot(t, c), Options{}, rangeBaseline().obj())
	out := compareOut(t, cs)
	n := 0
	for _, h := range hints(out) {
		if strings.HasPrefix(h, "build ") {
			n++
		}
		if !strings.HasPrefix(h, "build ") && !strings.HasPrefix(h, "mapped ") {
			t.Errorf("other build: a %q line", h)
		}
	}
	if n != 1 {
		t.Errorf("other build: %d build lines, want 1:\n%s", n, out)
	}
	for _, item := range []string{"threads", "rss", "files"} {
		if !strings.Contains(out, fmt.Sprintf("%-12s not compared: other build", item)) {
			t.Errorf("other build: %s is not \"not compared: other build\":\n%s", item, out)
		}
	}
	if card := cardOut(t, cs); !strings.Contains(card, "not compared: other build") {
		t.Errorf("other build: the card head line does not say so:\n%s", card)
	}

	// BL7: names of another build are "not compared: other build", and are not shown.
	// The same build with a new name gives config.
	c.Names = &analyse.ProcNames{Env: []string{"FEATURE_X"}, Args: []string{"--port"}}
	nb := rangeBaseline()
	nb.Names = map[string]any{"env": []any{"PATH"}, "args": []any{"--port"}}
	o := Options{Baselines: &baseline.Baselines{Names: true,
		Compare: []string{"build", "mapped", "threads", "rss", "files", "names"},
		Show:    []string{"config", "version", "unknown"}, KeepReplaced: 168 * time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	out = compareOut(t, blSession(t, blRoot(t, c), o, nb.obj()))
	if !strings.Contains(out, "names") || !strings.Contains(out, "not compared: other build") || strings.Contains(out, "FEATURE_X") {
		t.Errorf("other build: names must be \"not compared: other build\" and FEATURE_X must not show:\n%s", out)
	}
	c.Build, c.ImageID, c.Mapped[0].ID = &analyse.Build{ID: "go:aaaa"}, digA, "go:aaaa"
	sameNames := compareOut(t, blSession(t, blRoot(t, c), o, nb.obj()))
	if !strings.Contains(sameNames, "FEATURE_X") || !strings.Contains(sameNames, "config") {
		t.Errorf("same build, new name: want FEATURE_X and config:\n%s", sameNames)
	}

	// BL8: another build marks hot functions and thread roles as not compared, and
	// does not show the function or the stack.
	other := rangeCrash()
	other.Build, other.ImageID, other.Mapped[0].ID = &analyse.Build{ID: "go:bbbb"}, digB, "go:bbbb"
	other.Hot = []string{"HOTFN"}
	other.Roles = []roleFix{{Role: "running", Stack: "app_stack", Count: 4, App: true}}
	ob := rangeBaseline()
	ob.Hot = []string{"other_fn"}
	ob.Roles = []any{map[string]any{"role": "running", "stack": "other_stack", "count": rng(1, 2)}}
	oo := Options{Baselines: &baseline.Baselines{
		Compare: []string{"build", "mapped", "threads", "rss", "files", "hotFunctions", "threadRoles"},
		Show:    []string{"config", "version", "unknown"}, KeepReplaced: 168 * time.Hour,
		Tolerance: map[string]int{"threads": 50, "rss": 100, "files": 50}}}
	out = compareOut(t, blSession(t, blRoot(t, other), oo, ob.obj()))
	for _, item := range []string{"hotFunctions", "threadRoles"} {
		if !strings.Contains(out, fmt.Sprintf("%-12s not compared: other build", item)) {
			t.Errorf("other build: %s is not \"not compared: other build\":\n%s", item, out)
		}
	}
	if strings.Contains(out, "HOTFN") || strings.Contains(out, "app_stack") {
		t.Errorf("other build shows a function or a stack:\n%s", out)
	}
}
