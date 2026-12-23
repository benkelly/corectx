package baseline

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benkelly/corectx/internal/analyse"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Baselines connects the MCP server to the approved InspectBaseline objects (M6).
type Baselines struct {
	Dyn          dynamic.Interface
	Compare      []string       // baselines.compare, the org default
	Show         []string       // baselines.show: the hint classes on a card
	Names        bool           // baselines.names
	KeepReplaced time.Duration  // baselines.keepReplaced
	Tolerance    map[string]int // baselines.tolerance in percent, for threads, rss, and files
}

// DefaultTolerance is the chart default of baselines.tolerance, in percent (decision 5).
var DefaultTolerance = map[string]int{"threads": 50, "rss": 100, "files": 50}

var percent = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})%$`)

// ParseTolerance reads baselines.tolerance as JSON, such as {"threads":"50%"}. An item
// that is not given keeps its default.
func ParseTolerance(raw string) (map[string]int, error) {
	var in map[string]string
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, err
	}
	t := maps.Clone(DefaultTolerance)
	for k, v := range in {
		p, ok := parsePercent(v)
		if _, known := t[k]; !known || !ok {
			return nil, fmt.Errorf("%s: %q is not a percent from 0%% to 999%% of threads, rss, or files", k, v)
		}
		t[k] = p
	}
	return t, nil
}

func parsePercent(s string) (int, bool) {
	if !percent.MatchString(s) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(s, "%"))
	return n, err == nil
}

// RSSMiB converts resident memory in kB to MiB, rounded up: 0 kB is 0, 1 kB to 1024 kB
// is 1, and 1025 kB is 2. The recorder and the comparison both use it.
func RSSMiB(kb int64) int64 { return (kb + 1023) / 1024 }

// widen widens r by p percent on each side: low = floor(min × (1 − p)), high =
// ceil(max × (1 + p)), and low never below 0. 12 to 40 at 50% gives 6 to 60.
func widen(r countRange, p int) countRange {
	return countRange{Min: max(0, r.Min*(100-p)/100), Max: (r.Max*(100+p) + 99) / 100}
}

// Resource is the InspectBaseline resource.
var Resource = schema.GroupVersionResource{Group: "corectx.dev", Version: "v1alpha1", Resource: "inspectbaselines"}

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

const (
	// MinProfileSamples is the fewest samples before hot functions are compared.
	MinProfileSamples = 50
	// MaxThreadRoles is the most stacks a baseline stores.
	MaxThreadRoles = 20
	// MaxHotFunctions is the most hot functions a baseline stores, as in the schema.
	MaxHotFunctions = 10
)

// baselineItems are the items of a baseline, in the order of a result.
var baselineItems = []string{"build", "mapped", "threads", "rss", "files", "names", "hotFunctions", "threadRoles"}

// CrashMeta is the part of the meta.json of a crash that a comparison reads. ReadLive
// fills it from a live result.
type CrashMeta struct {
	Namespace      string              `json:"namespace"`
	Container      string              `json:"container"`
	ImageID        string              `json:"image_id"`
	Owner          *analyse.Owner      `json:"owner"`
	Build          *analyse.Build      `json:"build"`
	Mapped         []analyse.Mapped    `json:"mapped"`
	MappedMore     int                 `json:"mapped_more"` // mapped files after the cut at analyse.MaxMapped
	ExecMemory     *analyse.ExecMemory `json:"exec_memory"`
	Threads        *int                `json:"threads"`
	RSSKB          *int64              `json:"rss_kb"`
	Files          *int                `json:"files"`
	Names          *analyse.ProcNames  `json:"names,omitempty"`
	HotFunctions   []string            `json:"hot_functions,omitempty"`
	ThreadRoles    []analyse.RoleCount `json:"thread_roles,omitempty"`
	ProfileSamples int                 `json:"samples,omitempty"`
	Kind           string              `json:"-"` // the kind of a live result, such as stats. Empty for a crash
	Samples        []Sample            `json:"-"` // the samples of a stats result
}

func (m *CrashMeta) kind() string { return cmp.Or(m.Kind, "crash") }

type countRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// selector names the workload and the container of a baseline.
type selector struct{ Kind, Name, Container string }

// String cleans each part, because another person wrote the object.
func (s selector) String() string {
	return analyse.Clip(s.Kind) + " " + analyse.Clip(s.Name) + ", container " + analyse.Clip(s.Container)
}

// baseline is an InspectBaseline object. JSON matches the field names in any case.
type baseline struct {
	Metadata metav1.ObjectMeta `json:"metadata"`
	Spec     struct {
		Selector selector
		Expected struct {
			Image  string
			Build  struct{ ID, Version string }
			Mapped []struct {
				Path    string
				BuildID string
			}
			ExecMemory   *struct{ NoFile, Deleted, Memfd *countRange } // nil: no count. A missing part is 0
			Ranges       struct{ Threads, RSSMiB, Files *countRange }
			Names        *struct{ Env, Args []string }
			HotFunctions []string
			ThreadRoles  []struct {
				Role, Stack string
				Count       countRange
			}
		}
		Compare      []string
		Tolerance    struct{ Threads, RSS, Files string }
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

func (b *baseline) matches(m *CrashMeta) bool {
	s := b.Spec.Selector
	return m.Owner != nil && s.Kind == m.Owner.Kind && s.Name == m.Owner.Name && s.Container == m.Container
}

// sameWorkload reports whether two baselines select the same workload and container.
func (b *baseline) sameWorkload(other *baseline) bool { return b.Spec.Selector == other.Spec.Selector }

// digest returns the sha256 digest of an image ID, or "".
func digest(image string) string {
	if i := strings.LastIndex(image, "sha256:"); i >= 0 {
		return image[i:]
	}
	return ""
}

// sameBuild compares the build IDs, or the image digests if one has no build ID.
func (b *baseline) sameBuild(m *CrashMeta) (same, compared bool) {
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
func (o *Baselines) choose(list []baseline, m *CrashMeta, now time.Time) (*approvedBaseline, []string) {
	var notes, waiting []string
	approved := map[string]approvedBaseline{}
	for i := range list {
		b := &list[i]
		if b.Spec.Approval == nil {
			// The name only: a value of a baseline with no approval never reaches the output.
			if b.matches(m) {
				waiting = append(waiting, cutRunes(analyse.Clip(b.Metadata.Name), 63))
			}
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
		old, ok := approved[a.b.Spec.Replaces]
		if ok && !old.b.sameWorkload(a.b) && (old.b.matches(m) || a.b.matches(m)) {
			notes = append(notes, fmt.Sprintf("baseline %[1]s names %[2]s in spec.replaces, but the two are for different workloads, so it does not end %[2]s",
				analyse.Clip(name), analyse.Clip(old.b.Metadata.Name)))
		}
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
	if note := waitingNote(waiting); note != "" {
		notes = append(notes, note)
	}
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

// maxWaiting is the most names of baselines that wait for an approval in one note.
const maxWaiting = 5

// waitingNote names the matching baselines with no approval, at most maxWaiting.
func waitingNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	shown := names[:min(len(names), maxWaiting)]
	s := "baselines that match and wait for an approval: " + strings.Join(shown, ", ")
	if more := len(names) - len(shown); more > 0 {
		s += fmt.Sprintf(" and %d more", more)
	}
	return s
}

// CompareResult compares a crash or a live result with its active baseline. It returns nil if
// no approved baseline matches.
func (o *Baselines) CompareResult(ctx context.Context, m *CrashMeta, now time.Time) (*Comparison, []string, error) {
	list, err := o.Dyn.Resource(Resource).Namespace(m.Namespace).List(ctx, metav1.ListOptions{})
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
	a, notes := o.choose(bs, m, now)
	if a == nil {
		return nil, notes, nil
	}
	return o.compare(a, m), notes, nil
}

// replacedEnd returns the earliest end of keepReplaced of the approved successors of name.
// A successor of another workload does not count.
func (o *Baselines) replacedEnd(name string, approved map[string]approvedBaseline) (end time.Time, ok bool) {
	for _, s := range approved {
		if s.b.Spec.Replaces != name || !s.b.sameWorkload(approved[name].b) {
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

type Comparison struct {
	Name, by, specAt string
	at               time.Time
	items            []itemState
	hints            []hint
	otherBuild       bool
}

// compare compares m with the chosen baseline: the build, the mapped files, the
// executable memory, and the ranges. The other items are "not compared".
func (o *Baselines) compare(a *approvedBaseline, m *CrashMeta) *Comparison {
	b := a.b
	c := &Comparison{Name: m.Namespace + "/" + b.Metadata.Name, by: b.Spec.Approval.By, specAt: b.Spec.Approval.At, at: a.at}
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
			// A rebuilt binary is one difference: the build line has it.
			skipExe := c.otherBuild && slices.Contains(items, "build")
			c.compareMapped(b, m, hint{item: "mapped", fact: fact, class: class, rank: rank}, skipExe)
			c.compareExec(b, m)
		case "names":
			if c.otherBuild || !o.Names {
				c.items = append(c.items, itemState{item, "not compared: " + o.notCompared(item, m, c.otherBuild)})
				continue
			}
			h := hint{item: item, fact: fact, class: "unknown", rank: 4}
			if same && img != "" && img == wantImg {
				h.fact, h.class, h.rank = "", "config", 3
			}
			c.compareNames(b, m, h)
		case "hotFunctions", "threadRoles":
			if c.otherBuild {
				c.items = append(c.items, itemState{item, "not compared: " + o.notCompared(item, m, true)})
				continue
			}
			h := hint{item: item, fact: fact, class: "unknown", rank: 4}
			if same && img != "" && img == wantImg {
				h.fact, h.class, h.rank = "", "config", 3
			}
			if item == "hotFunctions" {
				c.compareHot(b, m, h)
			} else {
				c.compareRoles(b, m, h, o.percent(b, "threads"))
			}
		case "threads", "rss", "files":
			r := o.rangeOf(b, m, item)
			switch {
			case m.Kind == "stats" && !compared:
				c.items = append(c.items, itemState{item, "not compared: no build ID, and no image digest on one side"})
				continue
			case c.otherBuild || len(r.seen) == 0:
				c.items = append(c.items, itemState{item, "not compared: " + o.notCompared(item, m, c.otherBuild)})
				continue
			}
			// A range differs for config only with the same build and the same image.
			h := hint{item: item, fact: fact, class: "unknown", rank: 4}
			if same && img != "" && img == wantImg {
				h.fact, h.class, h.rank = "", "config", 3
			}
			c.compareRange(r, h, m.Kind == "stats")
		default:
			c.items = append(c.items, itemState{item, "not compared: " + o.notCompared(item, m, c.otherBuild)})
		}
	}
	slices.SortStableFunc(c.hints, func(x, y hint) int { return x.rank - y.rank })
	return c
}

func (o *Baselines) notCompared(item string, m *CrashMeta, otherBuild bool) string {
	switch {
	case otherBuild:
		return "other build"
	case item == "names" && !o.Names:
		return "baselines.names is off"
	case m.Kind == "stats" && len(m.Samples) == 0:
		return "the result has no samples"
	case !m.givesRanges() && slices.Contains([]string{"threads", "rss", "files"}, item):
		return "a " + m.Kind + " result has no ranges"
	case item == "files" && m.Kind == "stats" && !m.full():
		return "a stats result without full counts no open files"
	}
	k := "a " + m.kind() + " result"
	return map[string]string{"threads": k + " has no thread count", "rss": k + " has no resident memory",
		"files": k + " has no count of open files", "names": k + " has no names",
		"hotFunctions": k + " has no profile", "threadRoles": k + " has no thread roles"}[item]
}

func shortID(id string) string {
	if utf8.RuneCountInString(id) > 16 {
		return string([]rune(id)[:16]) + "..."
	}
	return id
}

// differentIDs shows two IDs that differ so that a reader sees the difference: the start
// and the end of each, or the full IDs when those are the same.
func differentIDs(a, b string) (string, string) {
	ends := func(id string) string {
		r := []rune(id)
		if len(r) <= 16+idEndRunes {
			return id
		}
		return string(r[:16]) + "..." + string(r[len(r)-idEndRunes:])
	}
	if ea, eb := ends(a), ends(b); ea != eb {
		return ea, eb
	}
	return a, b
}

// idEndRunes is the end of an ID that differentIDs shows after the start.
const idEndRunes = 8

func (c *Comparison) compareBuild(b *baseline, m *CrashMeta, same, compared bool, h hint) {
	seen, want := "", b.Spec.Expected.Build.ID
	if m.Build != nil {
		seen = m.Build.ID
	}
	switch {
	case m.Kind == "stats" && seen == "":
		reason := "no build ID"
		if m.Build != nil && m.Build.None != "" {
			reason = cutRunes(analyse.Clip(m.Build.None), 120)
		}
		c.items = append(c.items, itemState{"build", "not compared: " + reason})
		return
	case !compared:
		c.items = append(c.items, itemState{"build", "not compared: no build ID and no image digest on one side"})
		return
	case seen == "" || want == "":
		seen, want = digest(m.ImageID), digest(b.Spec.Expected.Image)
		if !same {
			seen, want = differentIDs(seen, want)
			seen, want = "image "+seen, "image "+want
		} else {
			seen, want = "image "+shortID(seen), "image "+shortID(want)
		}
	case same:
		seen, want = shortID(analyse.Clip(seen)), shortID(analyse.Clip(want))
	default:
		seen, want = differentIDs(analyse.Clip(seen), analyse.Clip(want))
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

// compareMapped compares the mapped files. With skipExe, the executable of another build
// ID is no difference, because the build line counts it.
func (c *Comparison) compareMapped(b *baseline, m *CrashMeta, h hint, skipExe bool) {
	reason := ""
	switch {
	case len(b.Spec.Expected.Mapped) == 0:
		reason = "the baseline has no mapped files"
	case m.Kind == "stats" && m.full():
		reason = "a stats result copies only the executable"
	case m.Kind == "stats":
		reason = "a stats result without full reads no executable"
	case len(m.Mapped) == 0:
		reason = "the result has no mapped files"
	}
	if reason != "" {
		c.items = append(c.items, itemState{"mapped", "not compared: " + reason})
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
		case w != "" && e.ID != "" && w != e.ID && !(e.Exe && skipExe):
			changed = append(changed, p)
		}
	}
	unlisted := 0
	for _, e := range b.Spec.Expected.Mapped {
		p := analyse.Clip(e.Path)
		switch {
		case seen[p]:
		case m.MappedMore > 0: // the file can be after the cut of the list
			seen[p] = true
			unlisted++
		default:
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
	if m.MappedMore > 0 {
		state = fmt.Sprintf("same in the list: %d files", len(want)-unlisted)
	}
	if len(c.hints) > n {
		var texts []string
		for _, d := range c.hints[n:] {
			t := d.text(cardNames, func(s string) string { return cutHead(s, cardNameRunes) })
			texts = append(texts, strings.TrimSuffix(t, d.fact)) // the hint line has the fact
		}
		state = "different: " + strings.Join(texts, ", ")
		if got := len(seen) - len(missing) - unlisted; got != len(want) && unlisted == 0 {
			state = fmt.Sprintf("different: expected %d files, seen %d: %s", len(want), got, strings.Join(texts, ", "))
		}
	}
	c.items = append(c.items, itemState{"mapped", state})
	if m.MappedMore > 0 {
		cut := fmt.Sprintf("not compared: %s of the process %s not in the list, which stops at %d mapped files",
			nFiles(m.MappedMore), isAre(m.MappedMore), analyse.MaxMapped)
		if unlisted > 0 {
			cut += fmt.Sprintf(", and %s of the baseline %s not in it", nFiles(unlisted), isAre(unlisted))
		}
		c.items = append(c.items, itemState{"mapped cut", cut})
	}
}

func nFiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func (c *Comparison) compareExec(b *baseline, m *CrashMeta) {
	e := b.Spec.Expected.ExecMemory
	if e == nil || m.ExecMemory == nil {
		reason := "the result has no count"
		switch {
		case e == nil:
			reason = "the baseline has no count of executable memory"
		case m.Kind == "stats":
			reason = "a stats result has no count of executable memory"
		}
		c.items = append(c.items, itemState{"exec memory", "not compared: " + reason})
		return
	}
	n := len(c.hints)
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

// compareNames compares the names of environment variables and of arguments. A new or a
// missing name uses the hint class of h. A nil list was not read.
func (c *Comparison) compareNames(b *baseline, m *CrashMeta, h hint) {
	if m.Names == nil {
		c.items = append(c.items, itemState{"names", "not compared: a " + m.kind() + " result has no names"})
		return
	}
	want := b.Spec.Expected.Names
	if want == nil {
		c.items = append(c.items, itemState{"names", "not compared: the baseline has no names"})
		return
	}
	n := len(c.hints)
	same := true
	for _, side := range []struct {
		item, label string
		seen, want  []string
	}{
		{"env names", "env", m.Names.Env, want.Env},
		{"arg names", "arg", m.Names.Args, want.Args},
	} {
		if side.seen == nil {
			c.items = append(c.items, itemState{side.item, "not compared: the result has no " + side.label + " names"})
			same = false
			continue
		}
		added, missing := nameDiff(side.seen, side.want)
		if len(added) == 0 && len(missing) == 0 {
			continue
		}
		same = false
		if len(added) > 0 {
			nh := h
			nh.item, nh.what, nh.names = side.item, fmt.Sprintf("expected %d names, seen %d, new", len(side.want), len(side.seen)), added
			c.hints = append(c.hints, nh)
		}
		if len(missing) > 0 {
			nh := h
			nh.item, nh.what, nh.names = side.item, fmt.Sprintf("expected %d names, seen %d, missing", len(side.want), len(side.seen)), missing
			c.hints = append(c.hints, nh)
		}
	}
	state := fmt.Sprintf("same: %d env names, %d arg names", len(m.Names.Env), len(m.Names.Args))
	if !same || len(c.hints) > n {
		state = "different"
	}
	c.items = append(c.items, itemState{"names", state})
}

// compareHot compares the top 5 hot functions of a profile with the baseline list. A
// function in that top 5 that is not in the baseline is a difference. A function that
// leaves the top 5 is not.
func (c *Comparison) compareHot(b *baseline, m *CrashMeta, h hint) {
	if m.Kind == "profile" && m.ProfileSamples < MinProfileSamples {
		c.items = append(c.items, itemState{"hotFunctions", "not compared: too few samples"})
		return
	}
	// A profile with enough samples and no list has no function at the hot share.
	if m.Kind != "profile" {
		c.items = append(c.items, itemState{"hotFunctions", "not compared: a " + m.kind() + " result has no profile"})
		return
	}
	if len(b.Spec.Expected.HotFunctions) == 0 {
		c.items = append(c.items, itemState{"hotFunctions", "not compared: the baseline has no hot functions"})
		return
	}
	want := map[string]bool{}
	for _, n := range b.Spec.Expected.HotFunctions {
		want[analyse.Clip(n)] = true
	}
	var added []string
	seen := map[string]bool{}
	top := m.HotFunctions[:min(5, len(m.HotFunctions))]
	for _, n := range top {
		p := analyse.Clip(n)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if !want[p] {
			added = append(added, p)
		}
	}
	if len(added) == 0 {
		c.items = append(c.items, itemState{"hotFunctions", fmt.Sprintf("same: %d functions", len(m.HotFunctions))})
		return
	}
	c.items = append(c.items, itemState{"hotFunctions", "different"})
	h.what, h.names = "new", added
	c.hints = append(c.hints, h)
}

// compareRoles compares the groups of a stack card. A new stack with application code, or
// a count outside the baseline range widened by p percent, is a difference. A new
// runtime-only stack is not. A baseline at MaxThreadRoles does not judge a new stack.
func (c *Comparison) compareRoles(b *baseline, m *CrashMeta, h hint, p int) {
	if m.Kind == "profile" || m.Kind == "stats" || m.Kind == "ping" || m.ThreadRoles == nil {
		c.items = append(c.items, itemState{"threadRoles", "not compared: a " + m.kind() + " result has no thread roles"})
		return
	}
	if len(b.Spec.Expected.ThreadRoles) == 0 {
		c.items = append(c.items, itemState{"threadRoles", "not compared: the baseline has no thread roles"})
		return
	}
	want := map[string]countRange{}
	for _, e := range b.Spec.Expected.ThreadRoles {
		if analyse.Clip(e.Role) == "crashing" {
			continue
		}
		if k := stackKey(e.Stack); k != "" {
			want[k] = widen(e.Count, p)
		}
	}
	full := len(b.Spec.Expected.ThreadRoles) >= MaxThreadRoles
	unjudged := false
	n := len(c.hints)
	seen := map[string]bool{}
	for _, e := range m.ThreadRoles {
		if analyse.Clip(e.Role) == "crashing" {
			continue
		}
		k := stackKey(e.Stack)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		r, ok := want[k]
		nh := h
		switch {
		case !ok && e.App && full:
			unjudged = true
		case !ok && e.App:
			nh.what = "new " + k
			c.hints = append(c.hints, nh)
		case ok && (e.Count < r.Min || e.Count > r.Max):
			nh.what = fmt.Sprintf("expected %d to %d seen %d", r.Min, r.Max, e.Count)
			c.hints = append(c.hints, nh)
		}
	}
	state := fmt.Sprintf("same: %d groups", len(m.ThreadRoles))
	if len(c.hints) > n {
		state = "different"
	}
	c.items = append(c.items, itemState{"threadRoles", state})
	if unjudged {
		c.items = append(c.items, itemState{"new stacks", fmt.Sprintf("not compared: the baseline holds the limit of %d stacks", MaxThreadRoles)})
	}
}

var (
	frameOffset = regexp.MustCompile(`\+0x[0-9a-fA-F]+`)
	frameAddr   = regexp.MustCompile(`(?i)^0x[0-9a-f]+\s+in\s+`)
	frameAt     = regexp.MustCompile(`\s+at\s+.+:\d+$`)
)

// stackKey keeps the function names of a stack summary. An address, a line number, and
// an offset are not part of the key.
func stackKey(stack string) string {
	var parts []string
	for _, frame := range strings.Split(stack, " → ") {
		f := strings.TrimSpace(frame)
		f = frameAddr.ReplaceAllString(f, "")
		f = frameAt.ReplaceAllString(f, "")
		f = frameOffset.ReplaceAllString(f, "")
		f = strings.TrimSpace(strings.TrimSuffix(f, "()"))
		f = analyse.Clip(f)
		if f != "" {
			parts = append(parts, f)
		}
	}
	return strings.Join(parts, " → ")
}

func nameDiff(seen, want []string) (added, missing []string) {
	ws, ss := map[string]bool{}, map[string]bool{}
	for _, n := range want {
		ws[analyse.Clip(n)] = true
	}
	for _, n := range seen {
		p := analyse.Clip(n)
		if ss[p] {
			continue
		}
		ss[p] = true
		if !ws[p] {
			added = append(added, p)
		}
	}
	for _, n := range want {
		if p := analyse.Clip(n); !ss[p] {
			ss[p] = true
			missing = append(missing, p)
		}
	}
	return added, missing
}

// seenRange is one range item of a result: the values, the widened range, and the unit.
type seenRange struct {
	seen []int
	want *countRange
	unit string
}

// percent returns the tolerance of item in percent: the smaller of the org tolerance and
// spec.tolerance, because a baseline can only narrow it (decision 2).
func (o *Baselines) percent(b *baseline, item string) int {
	t := b.Spec.Tolerance
	p, ok := o.Tolerance[item]
	if !ok {
		p = DefaultTolerance[item]
	}
	if q, ok := parsePercent(map[string]string{"threads": t.Threads, "rss": t.RSS, "files": t.Files}[item]); ok {
		p = min(p, q)
	}
	return p
}

// rangeOf returns the value of item in m and its range in b, widened by percent.
func (o *Baselines) rangeOf(b *baseline, m *CrashMeta, item string) seenRange {
	r := b.Spec.Expected.Ranges
	var s seenRange
	s.seen = m.values(item)
	switch item {
	case "threads":
		s.want = r.Threads
	case "rss":
		s.want, s.unit = r.RSSMiB, " MiB"
	case "files":
		s.want = r.Files
	}
	if s.want != nil {
		s.want = new(widen(*s.want, o.percent(b, item)))
	}
	return s
}

// compareRange compares the value of a crash, or each sample of a stats result, with the
// range.
func (c *Comparison) compareRange(s seenRange, h hint, samples bool) {
	if s.want == nil {
		c.items = append(c.items, itemState{h.item, "not compared: the baseline has no range"})
		return
	}
	expected := fmt.Sprintf("%d to %d%s", s.want.Min, s.want.Max, s.unit)
	if !samples {
		v := s.seen[0]
		if v >= s.want.Min && v <= s.want.Max {
			c.items = append(c.items, itemState{h.item, fmt.Sprintf("same: %d%s, expected %s", v, s.unit, expected)})
			return
		}
		c.items = append(c.items, itemState{h.item, "different"})
		h.what = fmt.Sprintf("expected %s seen %d%s", expected, v, s.unit)
		c.hints = append(c.hints, h)
		return
	}
	n, above, below := len(s.seen), 0, 0
	for _, v := range s.seen {
		if v > s.want.Max {
			above++
		}
		if v < s.want.Min {
			below++
		}
	}
	lo, hi := slices.Min(s.seen), slices.Max(s.seen)
	if above+below == 0 {
		c.items = append(c.items, itemState{h.item, fmt.Sprintf("same: %d samples from %d to %d%s, expected %s", n, lo, hi, s.unit, expected)})
		return
	}
	parts := []string{"expected " + expected}
	if above > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d samples above, highest %d%s", above, n, hi, s.unit))
	}
	if below > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d samples below, lowest %d%s", below, n, lo, s.unit))
	}
	c.items = append(c.items, itemState{h.item, "different"})
	h.what = strings.Join(parts, ", ")
	c.hints = append(c.hints, h)
}

// Counts returns the number of hints of each class.
func (c *Comparison) Counts() map[string]int {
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

func (c *Comparison) head(hidden int) string {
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
	s := fmt.Sprintf("BASELINE %s, approved by %s. %d of %d items differ", cutRunes(c.Name, 80),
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

// Section returns the BASELINE section of a card. A class that show leaves out is
// counted in the head line.
func (c *Comparison) Section(show []string) string {
	var shown []hint
	for _, h := range c.hints {
		if slices.Contains(show, h.class) {
			shown = append(shown, h)
		}
	}
	lines := []string{cutRunes(c.head(len(c.hints)-len(shown)), lineRunes)}
	size := utf8.RuneCountInString(lines[0]) + 1
	for _, it := range c.items {
		if it.state != "not compared: baselines.names is off" {
			continue
		}
		l := fmt.Sprintf("  %-12s %s", it.name, it.state)
		lines = append(lines, l)
		size += utf8.RuneCountInString(l) + 1
	}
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

// Full returns the text of compare_baseline: every item, and every name.
func (c *Comparison) Full(notes []string) string {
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
	WriteNotes(&b, notes)
	return b.String()
}

func WriteNotes(b *strings.Builder, notes []string) {
	if len(notes) > 0 {
		b.WriteString("NOTES\n")
	}
	for _, n := range notes {
		b.WriteString("  " + n + "\n")
	}
}
