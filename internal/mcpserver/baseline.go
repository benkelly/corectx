package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Baselines connects the MCP server to the approved InspectBaseline objects (M6).
type Baselines struct {
	Dyn          dynamic.Interface
	Compare      []string      // baselines.compare, the org default
	Show         []string      // baselines.show: the hint classes on a card
	Names        bool          // baselines.names
	KeepReplaced time.Duration // baselines.keepReplaced
}

// BaselineResource is the InspectBaseline resource.
var BaselineResource = schema.GroupVersionResource{Group: "corectx.dev", Version: "v1alpha1", Resource: "inspectbaselines"}

// The limits of the BASELINE section of a card. A name on the card keeps its last
// cardNameRunes runes, so that the line still shows the fact and the class.
const (
	sectionLines  = 10
	lineRunes     = 200
	sectionRunes  = 2000
	cardNames     = 3
	cardNameRunes = 40
	// approvalSkew is the most that the clock of the API server can be ahead of this one.
	approvalSkew = time.Minute
)

// baselineItems are the items of a baseline, in the order of a result.
var baselineItems = []string{"build", "mapped", "threads", "rss", "files", "names", "hotFunctions", "threadRoles"}

// crashMeta is the part of the meta.json of a crash that a comparison reads.
type crashMeta struct {
	Namespace  string              `json:"namespace"`
	Container  string              `json:"container"`
	ImageID    string              `json:"image_id"`
	Owner      *analyse.Owner      `json:"owner"`
	Build      *analyse.Build      `json:"build"`
	Mapped     []analyse.Mapped    `json:"mapped"`
	ExecMemory *analyse.ExecMemory `json:"exec_memory"`
}

type countRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// baseline is an InspectBaseline object. JSON matches the field names in any case.
type baseline struct {
	Metadata metav1.ObjectMeta `json:"metadata"`
	Spec     struct {
		Selector struct{ Kind, Name, Container string }
		Expected struct {
			Image  string
			Build  struct{ ID, Version string }
			Mapped []struct {
				Path    string
				BuildID string
			}
			ExecMemory struct{ NoFile, Deleted, Memfd *countRange }
		}
		Compare      []string
		Replaces     string
		KeepReplaced string
		Approval     *struct{ By, At string }
	}
}

type approvedBaseline struct {
	b  *baseline
	at time.Time // from the API server
}

// approvalTime returns the time of the one managedFields entry that set
// spec.approval.at. The API server writes that time, and the admission policy refuses
// each later change, so no client can choose it. spec.approval.at is only for people.
func approvalTime(b *baseline, now time.Time) (time.Time, error) {
	var times []time.Time
	for _, e := range b.Metadata.ManagedFields {
		var f struct {
			Spec struct {
				Approval struct {
					At json.RawMessage `json:"f:at"`
				} `json:"f:approval"`
			} `json:"f:spec"`
		}
		if e.FieldsV1 != nil && e.Time != nil && json.Unmarshal(e.FieldsV1.Raw, &f) == nil && f.Spec.Approval.At != nil {
			times = append(times, e.Time.UTC())
		}
	}
	switch {
	case len(times) != 1:
		return time.Time{}, fmt.Errorf("%d entries of metadata.managedFields set spec.approval, want 1", len(times))
	case times[0].After(now.Add(approvalSkew)):
		return time.Time{}, fmt.Errorf("its approval time %s from metadata.managedFields is in the future", times[0].Format(time.RFC3339))
	case times[0].Before(b.Metadata.CreationTimestamp.Time):
		return time.Time{}, fmt.Errorf("its approval time %s from metadata.managedFields is before its creation", times[0].Format(time.RFC3339))
	}
	return times[0], nil
}

func (b *baseline) matches(m *crashMeta) bool {
	s := b.Spec.Selector
	return m.Owner != nil && s.Kind == m.Owner.Kind && s.Name == m.Owner.Name && s.Container == m.Container
}

// digest returns the sha256 digest of an image ID, or "".
func digest(image string) string {
	if i := strings.LastIndex(image, "sha256:"); i >= 0 {
		return image[i:]
	}
	return ""
}

// sameBuild compares the build IDs, or the image digests if one has no build ID.
func (b *baseline) sameBuild(m *crashMeta) (same, compared bool) {
	seen, want := "", b.Spec.Expected.Build.ID
	if m.Build != nil {
		seen = m.Build.ID
	}
	if seen != "" && want != "" {
		return seen == want, true
	}
	img, wantImg := digest(m.ImageID), digest(b.Spec.Expected.Image)
	if img != "" && wantImg != "" {
		return img == wantImg, true
	}
	return false, false
}

// choose returns the active baseline for m: of the approved ones that match, a baseline
// of the same build, else the newest approval. A replaced baseline counts until the
// stricter keepReplaced after the approval of its successor. notes say why a matching
// baseline does not count.
func (o *Baselines) choose(list []baseline, m *crashMeta, now time.Time) (*approvedBaseline, []string) {
	var notes []string
	approved := map[string]approvedBaseline{}
	for i := range list {
		b := &list[i]
		if b.Spec.Approval == nil {
			continue
		}
		at, err := approvalTime(b, now)
		if err != nil {
			if b.matches(m) {
				notes = append(notes, fmt.Sprintf("baseline %s is not active: %s", b.Metadata.Name, err))
			}
			continue
		}
		approved[b.Metadata.Name] = approvedBaseline{b, at}
	}
	var active []approvedBaseline
	for name, a := range approved {
		if !a.b.matches(m) {
			continue
		}
		if end, ok := o.replacedEnd(name, approved); ok && !now.Before(end) {
			notes = append(notes, fmt.Sprintf("baseline %s is not active: it was replaced, and keepReplaced ended at %s", name, end.Format(time.RFC3339)))
			continue
		}
		active = append(active, a)
	}
	slices.SortFunc(active, func(x, y approvedBaseline) int {
		return cmp.Or(y.at.Compare(x.at), strings.Compare(x.b.Metadata.Name, y.b.Metadata.Name))
	})
	slices.Sort(notes)
	for i := range active {
		if same, _ := active[i].b.sameBuild(m); same {
			return &active[i], notes
		}
	}
	if len(active) == 0 {
		return nil, notes
	}
	return &active[0], notes
}

// replacedEnd returns the earliest end of keepReplaced of the approved successors of name.
func (o *Baselines) replacedEnd(name string, approved map[string]approvedBaseline) (end time.Time, ok bool) {
	for _, s := range approved {
		if s.b.Spec.Replaces != name {
			continue
		}
		keep := o.KeepReplaced
		if d, err := time.ParseDuration(s.b.Spec.KeepReplaced); err == nil && d < keep {
			keep = d
		}
		if e := s.at.Add(keep); !ok || e.Before(end) {
			end, ok = e, true
		}
	}
	return end, ok
}

// hint is one difference. names are paths, cleaned. rank orders the classes as the design
// says: a path outside the image, executable memory, version, config, every other unknown.
type hint struct {
	item, what string
	names      []string
	fact       string
	class      string
	rank       int
}

type itemState struct{ name, state string }

type comparison struct {
	name, by, specAt string
	at               time.Time
	items            []itemState
	hints            []hint
	otherBuild       bool
}

// compare compares m with the chosen baseline. BL3 compares the build, the mapped
// files, and the executable memory. The other items are "not compared".
func (o *Baselines) compare(a *approvedBaseline, m *crashMeta) *comparison {
	b := a.b
	c := &comparison{name: m.Namespace + "/" + b.Metadata.Name, by: b.Spec.Approval.By, specAt: b.Spec.Approval.At, at: a.at}
	items := slices.Clone(o.Compare)
	items = append(items, b.Spec.Compare...) // a baseline can add items, never remove them
	img, wantImg := digest(m.ImageID), digest(b.Spec.Expected.Image)
	class, fact, rank := "unknown", ", same image digest", 4
	switch {
	case img == "" || wantImg == "":
		fact = ", image digest unknown"
	case img != wantImg:
		class, fact, rank = "version", ", new image digest", 2
	}
	same, compared := b.sameBuild(m)
	c.otherBuild = compared && !same
	for _, item := range baselineItems {
		if !slices.Contains(items, item) {
			continue
		}
		switch item {
		case "build":
			c.compareBuild(b, m, same, compared, hint{item: "build", fact: fact, class: class, rank: rank})
		case "mapped":
			c.compareMapped(b, m, hint{item: "mapped", fact: fact, class: class, rank: rank})
			c.compareExec(b, m)
		default:
			c.items = append(c.items, itemState{item, "not compared: " + o.notCompared(item, c.otherBuild)})
		}
	}
	slices.SortStableFunc(c.hints, func(x, y hint) int { return x.rank - y.rank })
	return c
}

func (o *Baselines) notCompared(item string, otherBuild bool) string {
	switch {
	case otherBuild:
		return "other build"
	case item == "names" && !o.Names:
		return "baselines.names is off"
	}
	return map[string]string{"threads": "a crash result has no thread count", "rss": "a crash result has no resident memory",
		"files": "a crash result has no count of open files", "names": "a crash result has no names",
		"hotFunctions": "a crash result has no profile", "threadRoles": "a crash result has no thread roles"}[item]
}

func shortID(id string) string {
	if utf8.RuneCountInString(id) > 16 {
		return string([]rune(id)[:16]) + "..."
	}
	return id
}

func (c *comparison) compareBuild(b *baseline, m *crashMeta, same, compared bool, h hint) {
	seen, want := "", b.Spec.Expected.Build.ID
	if m.Build != nil {
		seen = m.Build.ID
	}
	switch {
	case !compared:
		c.items = append(c.items, itemState{"build", "not compared: no build ID and no image digest on one side"})
		return
	case seen == "" || want == "":
		seen, want = "image "+shortID(digest(m.ImageID)), "image "+shortID(digest(b.Spec.Expected.Image))
	default:
		seen, want = shortID(analyse.Clip(seen)), shortID(analyse.Clip(want))
	}
	if same {
		c.items = append(c.items, itemState{"build", "same: " + seen})
		return
	}
	c.items = append(c.items, itemState{"build", "different"})
	h.what = "expected " + want + " seen " + seen
	c.hints = append(c.hints, h)
}

// outsideImage reports whether a path is in a place that no image brings.
func outsideImage(path string) bool {
	for _, p := range []string{"/tmp/", "/dev/shm/", "/proc/"} {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

func (c *comparison) compareMapped(b *baseline, m *crashMeta, h hint) {
	if len(m.Mapped) == 0 || len(b.Spec.Expected.Mapped) == 0 {
		c.items = append(c.items, itemState{"mapped", "not compared: no mapped files in the result or the baseline"})
		return
	}
	want := map[string]string{}
	for _, e := range b.Spec.Expected.Mapped {
		want[analyse.Clip(e.Path)] = e.BuildID
	}
	seen := map[string]bool{}
	var outside, added, changed, missing []string
	for _, e := range m.Mapped {
		p := analyse.Clip(e.Path)
		if seen[p] {
			continue
		}
		seen[p] = true
		w, ok := want[p]
		switch {
		case !ok && outsideImage(p):
			outside = append(outside, p)
		case !ok:
			added = append(added, p)
		case w != "" && e.ID != "" && w != e.ID:
			changed = append(changed, p)
		}
	}
	for _, e := range b.Spec.Expected.Mapped {
		if p := analyse.Clip(e.Path); !seen[p] {
			seen[p] = true
			missing = append(missing, p)
		}
	}
	n := len(c.hints)
	if len(outside) > 0 {
		c.hints = append(c.hints, hint{item: "mapped", what: "new", names: outside, fact: ", a path outside the image", class: "unknown"})
	}
	for _, d := range []struct {
		what  string
		names []string
	}{{"new", added}, {"missing", missing}, {"other build ID of", changed}} {
		if len(d.names) > 0 {
			h.what, h.names = d.what, d.names
			c.hints = append(c.hints, h)
		}
	}
	state := fmt.Sprintf("same: %d files", len(want))
	if len(c.hints) > n {
		state = fmt.Sprintf("different: expected %d files, seen %d", len(want), len(seen)-len(missing))
	}
	c.items = append(c.items, itemState{"mapped", state})
}

func (c *comparison) compareExec(b *baseline, m *crashMeta) {
	if m.ExecMemory == nil {
		c.items = append(c.items, itemState{"exec memory", "not compared: the result has no count"})
		return
	}
	n := len(c.hints)
	e := b.Spec.Expected.ExecMemory
	for _, k := range []struct {
		label string
		seen  int
		r     *countRange
	}{{"regions with no file", m.ExecMemory.NoFile, e.NoFile}, {"deleted file regions", m.ExecMemory.Deleted, e.Deleted},
		{"memfd regions", m.ExecMemory.Memfd, e.Memfd}} {
		r := cmp.Or(k.r, &countRange{})
		if k.seen <= r.Max {
			continue
		}
		expected := fmt.Sprint(r.Min)
		if r.Min != r.Max {
			expected = fmt.Sprintf("%d to %d", r.Min, r.Max)
		}
		c.hints = append(c.hints, hint{item: "exec memory", what: fmt.Sprintf("expected %s %s, seen %d", expected, k.label, k.seen),
			class: "unknown", rank: 1})
	}
	state := fmt.Sprintf("same: %d with no file, %d deleted, %d memfd", m.ExecMemory.NoFile, m.ExecMemory.Deleted, m.ExecMemory.Memfd)
	if len(c.hints) > n {
		state = "different"
	}
	c.items = append(c.items, itemState{"exec memory", state})
}

// counts returns the number of hints of each class.
func (c *comparison) counts() map[string]int {
	n := map[string]int{"config": 0, "version": 0, "unknown": 0}
	for _, h := range c.hints {
		n[h.class]++
	}
	return n
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// cutHead keeps the last n runes of a path: the file name tells most.
func cutHead(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n+1:])
	}
	return s
}

func (c *comparison) head(hidden int) string {
	differ, compared, notCompared := 0, 0, 0
	for _, it := range c.items {
		switch {
		case strings.HasPrefix(it.state, "not compared"):
			notCompared++
		case it.state == "different" || strings.HasPrefix(it.state, "different:"):
			differ++
			compared++
		default:
			compared++
		}
	}
	s := fmt.Sprintf("BASELINE %s, approved by %s. %d of %d items differ", cutRunes(c.name, 80),
		cutRunes(analyse.Clip(c.by), 40), differ, compared)
	if notCompared > 0 {
		s += fmt.Sprintf(", %d not compared", notCompared)
		if c.otherBuild {
			s += ": other build"
		}
	}
	if hidden > 0 {
		s += fmt.Sprintf(", %d lines not shown (baselines.show)", hidden)
	}
	return s + ". Each line is a hint, not a verdict."
}

// text is the text of a hint with at most max names, each cut by cut.
func (h hint) text(max int, cut func(string) string) string {
	s := h.what
	if len(h.names) > 0 {
		shown := h.names[:min(len(h.names), max)]
		var parts []string
		for _, n := range shown {
			parts = append(parts, cut(n))
		}
		s += " " + strings.Join(parts, ", ")
		if more := len(h.names) - len(shown); more > 0 {
			s += fmt.Sprintf(" and %d more", more)
		}
	}
	return s + h.fact
}

func hintLine(item, text, class string) string {
	return fmt.Sprintf("  %-12s %s   %s", item, text, class)
}

// section returns the BASELINE section of a card. A class that show leaves out is
// counted in the head line.
func (c *comparison) section(show []string) string {
	var shown []hint
	for _, h := range c.hints {
		if slices.Contains(show, h.class) {
			shown = append(shown, h)
		}
	}
	lines := []string{cutRunes(c.head(len(c.hints)-len(shown)), lineRunes)}
	size := utf8.RuneCountInString(lines[0]) + 1
	for i, h := range shown {
		room := lineRunes - utf8.RuneCountInString(hintLine(h.item, "", h.class))
		l := hintLine(h.item, cutRunes(h.text(cardNames, func(s string) string { return cutHead(s, cardNameRunes) }), room), h.class)
		more := fmt.Sprintf("  and %d more lines: call compare_baseline", len(shown)-i)
		need := utf8.RuneCountInString(l) + 1
		if i < len(shown)-1 {
			need += utf8.RuneCountInString(more) + 1 // room for the "more" line after this one
		}
		if len(lines) > sectionLines-1 && i < len(shown)-1 || len(lines) > sectionLines || size+need > sectionRunes {
			lines = append(lines, more)
			break
		}
		lines = append(lines, l)
		size += utf8.RuneCountInString(l) + 1
	}
	return strings.Join(lines, "\n") + "\n"
}

// full returns the text of compare_baseline: every item, and every name.
func (c *comparison) full(notes []string) string {
	var b strings.Builder
	b.WriteString(c.head(0) + "\n")
	fmt.Fprintf(&b, "APPROVED %s, the time of the API server. spec.approval.at is %s.\n", c.at.Format(time.RFC3339),
		cutRunes(analyse.Clip(c.specAt), 64))
	b.WriteString("ITEMS\n")
	for _, it := range c.items {
		fmt.Fprintf(&b, "  %-12s %s\n", it.name, it.state)
	}
	if len(c.hints) == 0 {
		b.WriteString("No differences.\n")
	} else {
		b.WriteString("DIFFERENCES\n")
	}
	for _, h := range c.hints {
		b.WriteString(hintLine(h.item, h.text(cardNames, func(s string) string { return s }), h.class) + "\n")
		if len(h.names) > cardNames {
			for _, n := range h.names[cardNames:] {
				b.WriteString("    " + n + "\n")
			}
		}
	}
	writeNotes(&b, notes)
	return b.String()
}

func writeNotes(b *strings.Builder, notes []string) {
	if len(notes) > 0 {
		b.WriteString("NOTES\n")
	}
	for _, n := range notes {
		b.WriteString("  " + n + "\n")
	}
}

func (h *handlers) crashMeta(ctx context.Context, id string) (*crashMeta, error) {
	raw, err := h.store.Get(ctx, id, "meta.json")
	if err != nil {
		return nil, fmt.Errorf("crash %s has no meta.json: %w", id, err)
	}
	var m crashMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("crash %s: bad meta.json: %w", id, err)
	}
	return &m, nil
}

// compareCrash compares a crash with its active baseline, and logs the result. It
// returns nil if no approved baseline matches.
func (h *handlers) compareCrash(ctx context.Context, id string, m *crashMeta) (*comparison, []string, error) {
	if m.Owner == nil || !namespaceName.MatchString(m.Namespace) {
		return nil, []string{"the crash has no owner or no namespace in meta.json. An older corectx captured it"}, nil
	}
	list, err := h.baselines.Dyn.Resource(BaselineResource).Namespace(m.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	bs := make([]baseline, 0, len(list.Items))
	for _, u := range list.Items {
		var b baseline
		if raw, err := u.MarshalJSON(); err == nil && json.Unmarshal(raw, &b) == nil {
			bs = append(bs, b)
		}
	}
	a, notes := h.baselines.choose(bs, m, h.clock())
	if a == nil {
		return nil, notes, nil
	}
	c := h.baselines.compare(a, m)
	n := c.counts()
	// Counts only: a comparison reads no values, and a log line holds no path.
	h.events.Info("baseline compared", "id", id, "baseline", c.name, "unknown", n["unknown"], "version", n["version"], "config", n["config"])
	return c, notes, nil
}

// withBaseline adds the BASELINE section after the WHERE line of a card. A failed
// comparison leaves the card as it is.
func (h *handlers) withBaseline(ctx context.Context, id, card string) string {
	if h.baselines == nil {
		return card
	}
	m, err := h.crashMeta(ctx, id)
	if err != nil {
		return card
	}
	c, _, err := h.compareCrash(ctx, id, m)
	if err != nil {
		h.events.Warn("baseline: compare", "id", id, "error", clean(err.Error(), 300))
		return card
	}
	if c == nil {
		return card
	}
	sec := c.section(h.baselines.Show)
	if i := strings.Index(card, "\nWHERE "); i >= 0 {
		end := i + 1 + strings.IndexByte(card[i+1:], '\n') + 1
		if end > i+1 {
			return card[:end] + sec + card[end:]
		}
	}
	return card + "\n```text\n" + sec + "```\n"
}

type compareBaselineArgs struct {
	Namespace string `json:"namespace" jsonschema:"Kubernetes namespace of the crash, from list_crashes"`
	ID        string `json:"id" jsonschema:"crash ID from list_crashes, such as 1796653023-10255"`
}

func (h *handlers) compareBaseline(ctx context.Context, _ *mcp.CallToolRequest, a compareBaselineArgs) (*mcp.CallToolResult, any, error) {
	if err := checkID(a.ID); err != nil {
		return nil, nil, err
	}
	if !namespaceName.MatchString(a.Namespace) {
		return nil, nil, fmt.Errorf("bad namespace %q", a.Namespace)
	}
	m, err := h.crashMeta(ctx, a.ID)
	if err != nil {
		return nil, nil, err
	}
	// A model must not compare a crash with the baselines of another namespace.
	if m.Namespace != a.Namespace {
		return nil, nil, fmt.Errorf("namespace %q differs from the namespace of crash %s", a.Namespace, a.ID)
	}
	c, notes, err := h.compareCrash(ctx, a.ID, m)
	if err != nil {
		return nil, nil, errors.New(clean(err.Error(), 300))
	}
	if c == nil {
		var b strings.Builder
		owner := "no owner"
		if m.Owner != nil {
			owner = analyse.Clip(m.Owner.Kind) + " " + analyse.Clip(m.Owner.Name)
		}
		fmt.Fprintf(&b, "No approved baseline matches %s, container %s, in namespace %s.\n", owner, analyse.Clip(m.Container), a.Namespace)
		writeNotes(&b, notes)
		return text(b.String()), nil, nil
	}
	return text(c.full(notes)), nil, nil
}
