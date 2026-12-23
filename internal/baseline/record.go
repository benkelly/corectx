package baseline

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/live"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// maxMetaBytes bounds the read of one meta.json. With 512 mapped files of 300 runes,
// each escaped to 6 bytes at most, a meta.json holds about 1 MiB.
const maxMetaBytes = 4 << 20

// maxSources is the most sources of a baseline, the maxItems of spec.sources.
const maxSources = 20

var imageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// RecordOptions are the flags of corectx baseline record.
type RecordOptions struct {
	Namespace, Name, Replaces string
	From                      []string
	DryRun                    bool
	Context                   string // the kubeconfig context of the record, for the approval hint
}

// SourceReader opens one file of a crash, or of live/<id> for a live result, in S3.
type SourceReader interface {
	Open(ctx context.Context, id, name string) (io.ReadCloser, error)
}

// recordSource is the part of the meta.json of a crash or a live result that a recording
// reads.
type recordSource struct {
	ID string `json:"id"`
	CrashMeta
}

// label names a source in a message: "crash <id>" or "live result <id>".
func (s *recordSource) label() string {
	if s.Kind != "" {
		return "live result " + s.ID
	}
	return "crash " + s.ID
}

type proposedFile struct {
	path, buildID string
	none          string // the reason for no build ID, from the first source that gives one
	in            int    // the number of sources that map it
}

type proposal struct {
	srcs       []*recordSource
	mapped     []proposedFile
	withMapped int          // the sources with a mapped list
	exec       []countRange // no file, deleted, memfd. Nil if no source has a count
	ranges     []proposedRange
	names      []proposedName
	hot        []proposedName
	roles      []proposedRole
	notes      []string
}

// proposedRole is one stack in the union, with a count range from the sources that have it.
type proposedRole struct {
	role, stack string
	r           countRange
	in, with    int
}

// proposedName is one name in the union. in is the number of sources that have it.
// with is the number of sources that have a list of that kind.
type proposedName struct {
	kind, name string
	in, with   int
}

// proposedRange is a range of spec.expected.ranges, from the lowest to the highest value
// of all sources.
type proposedRange struct {
	key, what, unit string
	r               countRange
}

// rangeItems are the items of spec.expected.ranges, and their item in a comparison.
var rangeItems = []struct{ key, item, what, unit string }{
	{"threads", "threads", "threads", ""},
	{"rssMiB", "rss", "resident memory", " MiB"},
	{"files", "files", "open files", ""},
}

// Record builds a proposed baseline from crashes and stats, stacks, and core results,
// prints it, and creates it with no approval. Every input is checked before the call to
// the API server, except that --replaces names a baseline of the same workload.
func Record(ctx context.Context, o RecordOptions, src SourceReader, kube kubernetes.Interface, dyn dynamic.Interface, out io.Writer) error {
	if err := o.Check(); err != nil {
		return err
	}
	srcs := make([]*recordSource, len(o.From))
	for i, id := range o.From {
		s, err := readSource(ctx, src, id, o.Namespace)
		if err != nil {
			return err
		}
		srcs[i] = s
	}
	p, err := propose(srcs)
	if err != nil {
		return err
	}
	recorder, err := live.WhoAmI(ctx, kube)
	if err != nil {
		return err
	}
	if recorder == "" {
		return errors.New("the API server gives no user name for this kubeconfig")
	}
	if err := checkReplaces(ctx, o, p.selector(), dyn); err != nil {
		return err
	}
	fmt.Fprint(out, p.text(o, recorder))
	if o.DryRun {
		fmt.Fprintln(out, "dry run: nothing created")
		return nil
	}
	if _, err := dyn.Resource(Resource).Namespace(o.Namespace).Create(ctx, p.object(o, recorder), metav1.CreateOptions{}); err != nil {
		return err
	}
	kubectl := "kubectl"
	if o.Context != "" {
		kubectl += " --context " + shellWord(o.Context)
	}
	fmt.Fprintf(out, "created %s/%s with no approval. Another person must approve it:\n"+
		"  %s -n %s patch inspectbaseline %s --type merge -p '{\"spec\":{\"approval\":{\"by\":\"<user name>\",\"at\":\"<time>\"}}}'\n",
		o.Namespace, o.Name, kubectl, o.Namespace, o.Name)
	return nil
}

// selector is the workload of the sources, which is the same in all of them.
func (p *proposal) selector() selector {
	first := p.srcs[0]
	return selector{analyse.Clip(first.Owner.Kind), analyse.Clip(first.Owner.Name), analyse.Clip(first.Container)}
}

// checkReplaces refuses --replaces if that baseline does not exist, or is for another
// workload than the new one.
func checkReplaces(ctx context.Context, o RecordOptions, sel selector, dyn dynamic.Interface) error {
	if o.Replaces == "" {
		return nil
	}
	u, err := dyn.Resource(Resource).Namespace(o.Namespace).Get(ctx, o.Replaces, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("--replaces %s does not exist in namespace %s, so %s cannot replace it", o.Replaces, o.Namespace, o.Name)
	}
	if err != nil {
		return err
	}
	var old baseline
	raw, err := u.MarshalJSON()
	if err == nil {
		err = json.Unmarshal(raw, &old)
	}
	if err != nil {
		return fmt.Errorf("--replaces %s: %w", o.Replaces, err)
	}
	if old.Spec.Selector != sel {
		return fmt.Errorf("--replaces %s is for %s, but %s is for %s. A baseline replaces only a baseline of the same workload",
			o.Replaces, old.Spec.Selector, o.Name, sel)
	}
	return nil
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._@:/=+-]+$`)

// shellWord returns s as one word that a POSIX shell reads as s.
func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// Check checks the flags. Record calls it too.
func (o RecordOptions) Check() error {
	if !live.NamespacePattern.MatchString(o.Namespace) {
		return fmt.Errorf("--namespace %q is not a namespace name", o.Namespace)
	}
	if errs := validation.IsDNS1123Subdomain(o.Name); len(errs) > 0 {
		return fmt.Errorf("--name %q: %s", o.Name, strings.Join(errs, ", "))
	}
	if errs := validation.IsDNS1123Subdomain(o.Replaces); o.Replaces != "" && len(errs) > 0 {
		return fmt.Errorf("--replaces %q: %s", o.Replaces, strings.Join(errs, ", "))
	}
	switch {
	case len(o.From) == 0:
		return errors.New("give at least one --from")
	case len(o.From) > maxSources:
		return fmt.Errorf("give at most %d --from, not %d", maxSources, len(o.From))
	}
	for i, id := range o.From {
		switch {
		case !live.IDPattern.MatchString(id) && (!live.CrashIDPattern.MatchString(id) || len(id) > 300):
			return fmt.Errorf("--from %q: bad crash ID or live ID", id)
		case slices.Contains(o.From[:i], id):
			return fmt.Errorf("--from %s is given twice", id)
		}
	}
	return nil
}

func readSource(ctx context.Context, src SourceReader, id, namespace string) (*recordSource, error) {
	var s recordSource
	if live.IDPattern.MatchString(id) {
		m, err := ReadLive(ctx, src, id)
		if err != nil {
			return nil, err
		}
		if !slices.Contains([]string{"stats", "stacks", "core", "profile"}, m.Kind) {
			return nil, fmt.Errorf("live result %s is a %s result, which gives no items for a baseline. Give crash IDs, or live IDs of stats, stacks, core, or profile results", id, m.Kind)
		}
		if m.Kind == "profile" && m.ProfileSamples < MinProfileSamples {
			return nil, fmt.Errorf("live result %s is a profile with %d samples. A baseline needs a profile with at least %d samples", id, m.ProfileSamples, MinProfileSamples)
		}
		s = recordSource{ID: id, CrashMeta: *m}
	} else {
		raw, err := readAtMost(ctx, src, id, "meta.json", maxMetaBytes)
		if err != nil {
			return nil, fmt.Errorf("crash %s: %w", id, err)
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("crash %s: bad meta.json: %w", id, err)
		}
		analyse.CleanStoredNames(s.Names)
		s.HotFunctions = CleanList(s.HotFunctions)
		s.ThreadRoles = CleanRoles(s.ThreadRoles)
		if s.ID != id {
			return nil, fmt.Errorf("crash %s: meta.json has the id %q", id, analyse.Clip(s.ID))
		}
	}
	if s.Namespace != namespace {
		return nil, fmt.Errorf("%s is in namespace %q, not in %s", s.label(), analyse.Clip(s.Namespace), namespace)
	}
	return &s, nil
}

// missing names the items that a source needs and does not have. A stats result has no
// mapped list and no count of executable memory.
func (s *recordSource) missing() []string {
	maps := s.Kind != "stats" && s.Kind != "profile" // a crash, a stacks result, or a core result
	var m []string
	for _, c := range []struct {
		bad  bool
		what string
	}{
		{maps && len(s.Mapped) == 0, "no mapped list"},
		{s.Owner == nil || s.Owner.Kind == "" || s.Owner.Name == "", "no owner"},
		{s.Container == "", "no container"},
		{s.Build == nil || s.Build.ID == "", "no build ID"},
		{!imageDigest.MatchString(digest(s.ImageID)), "no image digest"},
		{maps && s.ExecMemory == nil, "no count of executable memory"},
	} {
		if c.bad {
			m = append(m, c.what)
		}
	}
	return m
}

// differ returns an error if the sources have more than one value. ids and vals are
// parallel. A source with no value is left out.
func differ(what string, ids, vals []string) error {
	by := map[string][]string{}
	var order []string
	for i, v := range vals {
		if _, ok := by[v]; !ok {
			order = append(order, v)
		}
		by[v] = append(by[v], ids[i])
	}
	if len(order) < 2 {
		return nil
	}
	var parts []string
	for _, v := range order {
		parts = append(parts, v+" in "+strings.Join(by[v], ", "))
	}
	return fmt.Errorf("the sources differ in %s: %s. Record each version as its own baseline", what, strings.Join(parts, "; "))
}

func propose(srcs []*recordSource) (*proposal, error) {
	for _, s := range srcs {
		if m := s.missing(); len(m) > 0 && s.Kind == "stats" {
			return nil, fmt.Errorf("%s has %s. Request a stats result with full, which reads the build of the executable", s.label(), strings.Join(m, ", "))
		} else if len(m) > 0 && s.Kind != "" {
			return nil, fmt.Errorf("%s has %s. An older corectx made it, or the Job could not read it", s.label(), strings.Join(m, ", "))
		} else if len(m) > 0 {
			return nil, fmt.Errorf("crash %s has %s. An older corectx captured it, or the node agent could not read it", s.ID, strings.Join(m, ", "))
		}
	}
	ids := make([]string, len(srcs))
	for i, s := range srcs {
		ids[i] = s.ID
	}
	for _, d := range []struct {
		what string
		key  func(*recordSource) string
	}{
		{"the owner", func(s *recordSource) string { return analyse.Clip(s.Owner.Kind) + " " + analyse.Clip(s.Owner.Name) }},
		{"the container", func(s *recordSource) string { return analyse.Clip(s.Container) }},
		{"the build ID", func(s *recordSource) string { return analyse.Clip(s.Build.ID) }},
		{"the image digest", func(s *recordSource) string { return digest(s.ImageID) }},
	} {
		vals := make([]string, len(srcs))
		for i, s := range srcs {
			vals[i] = d.key(s)
		}
		if err := differ(d.what, ids, vals); err != nil {
			return nil, err
		}
	}

	p := &proposal{srcs: srcs}
	files := map[string]*proposedFile{}
	type seen struct{ ids, vals []string }
	builds := map[string]*seen{}
	var cut []string
	for i, s := range srcs {
		if len(s.Mapped) > 0 {
			p.withMapped++
		}
		if s.MappedMore > 0 {
			cut = append(cut, fmt.Sprintf("%s (%s not listed)", s.ID, nFiles(s.MappedMore)))
		}
		in := map[string]bool{}
		for _, e := range s.Mapped {
			path, id := analyse.Clip(e.Path), analyse.Clip(e.ID)
			f := files[path]
			if f == nil {
				f = &proposedFile{path: path}
				files[path] = f
			}
			if in[path] {
				return nil, fmt.Errorf("%s lists the mapped path %s twice. Record from other sources", s.label(), path)
			}
			in[path] = true
			f.in++
			f.none = cmp.Or(f.none, analyse.Clip(e.None))
			if id == "" {
				continue
			}
			f.buildID = cmp.Or(f.buildID, id)
			b := builds[path]
			if b == nil {
				b = &seen{}
				builds[path] = b
			}
			if !slices.Contains(b.ids, ids[i]) {
				b.ids, b.vals = append(b.ids, ids[i]), append(b.vals, id)
			}
		}
		e := s.ExecMemory
		if e == nil {
			continue
		}
		for k, n := range []int{e.NoFile, e.Deleted, e.Memfd} {
			if len(p.exec) <= k {
				p.exec = append(p.exec, countRange{n, n})
			}
			p.exec[k] = countRange{min(p.exec[k].Min, n), max(p.exec[k].Max, n)}
		}
	}
	for _, f := range files {
		p.mapped = append(p.mapped, *f)
	}
	slices.SortFunc(p.mapped, func(a, b proposedFile) int { return strings.Compare(a.path, b.path) })
	for _, f := range p.mapped {
		if b := builds[f.path]; b != nil {
			if err := differ("the build ID of "+f.path, b.ids, b.vals); err != nil {
				return nil, err
			}
		}
	}
	if len(p.mapped) > analyse.MaxMapped {
		return nil, fmt.Errorf("the sources map %d files together, more than %d. Record from fewer sources", len(p.mapped), analyse.MaxMapped)
	}
	if p.withMapped == 0 {
		p.notes = append(p.notes, "no source has a mapped list, so the baseline has no mapped files")
	}
	if len(cut) > 0 {
		p.notes = append(p.notes, fmt.Sprintf("the mapped list is cut in %s. The baseline holds only the first %d files of each cut list, "+
			"so a comparison can show another file of the process as new", strings.Join(cut, ", "), analyse.MaxMapped))
	}
	if p.exec == nil {
		p.notes = append(p.notes, "no source has a count of executable memory, so the baseline has no range for it")
	}
	p.proposeRanges()
	p.proposeNames()
	p.proposeHot()
	p.proposeRoles()
	return p, nil
}

// proposeNames sets the union of names. A source with no list for a kind gives no list
// for that kind, and a note names the source.
func (p *proposal) proposeNames() {
	for _, kind := range []struct {
		key, label string
		list       func(*recordSource) []string
	}{
		{"env", "env names", func(s *recordSource) []string {
			if s.Names == nil {
				return nil
			}
			return s.Names.Env
		}},
		{"args", "arg names", func(s *recordSource) []string {
			if s.Names == nil {
				return nil
			}
			return s.Names.Args
		}},
	} {
		var lacking []string
		counts := map[string]int{}
		var order []string
		with := 0
		for _, s := range p.srcs {
			list := kind.list(s)
			if s.Names == nil || list == nil {
				lacking = append(lacking, s.ID)
				continue
			}
			with++
			seen := map[string]bool{}
			for _, n := range list {
				n = analyse.Clip(n)
				if n == "" || seen[n] {
					continue
				}
				seen[n] = true
				if counts[n] == 0 {
					order = append(order, n)
				}
				counts[n]++
			}
		}
		if len(lacking) > 0 {
			p.notes = append(p.notes, fmt.Sprintf("no %s: no list in %s", kind.label, strings.Join(lacking, ", ")))
			continue
		}
		for _, n := range order {
			p.names = append(p.names, proposedName{kind.key, n, counts[n], with})
		}
	}
}

// proposeHot sets the union of hot function names. A source with no list gives no list,
// and a note names the source.
func (p *proposal) proposeHot() {
	var lacking []string
	counts := map[string]int{}
	var order []string
	with := 0
	for _, s := range p.srcs {
		if s.HotFunctions == nil {
			lacking = append(lacking, s.ID)
			continue
		}
		with++
		seen := map[string]bool{}
		for _, n := range s.HotFunctions {
			n = analyse.Clip(n)
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			if counts[n] == 0 {
				order = append(order, n)
			}
			counts[n]++
		}
	}
	if len(lacking) > 0 {
		p.notes = append(p.notes, fmt.Sprintf("no hot functions: no list in %s", strings.Join(lacking, ", ")))
		return
	}
	// The names in the most sources come first. The sort keeps the order seen.
	slices.SortStableFunc(order, func(a, b string) int { return counts[b] - counts[a] })
	if len(order) > MaxHotFunctions {
		p.notes = append(p.notes, fmt.Sprintf("the union has %d hot functions, so the baseline keeps %d", len(order), MaxHotFunctions))
		order = order[:MaxHotFunctions]
	}
	for _, n := range order {
		p.hot = append(p.hot, proposedName{name: n, in: counts[n], with: with})
	}
}

// proposeRoles sets the union of stacks, with a count range from the sources that have
// each stack. A source with no list gives no list, and a note names the source.
func (p *proposal) proposeRoles() {
	var lacking []string
	type acc struct {
		role string
		r    countRange
		in   int
	}
	counts := map[string]*acc{}
	var order []string
	with := 0
	for _, s := range p.srcs {
		if s.ThreadRoles == nil {
			lacking = append(lacking, s.ID)
			continue
		}
		with++
		seen := map[string]bool{}
		for _, e := range s.ThreadRoles {
			role, stack := analyse.Clip(e.Role), stackKey(e.Stack)
			if role == "" || role == "crashing" || stack == "" {
				continue
			}
			if seen[stack] {
				continue
			}
			seen[stack] = true
			a := counts[stack]
			if a == nil {
				a = &acc{role: role, r: countRange{e.Count, e.Count}}
				counts[stack] = a
				order = append(order, stack)
			}
			a.in++
			a.r = countRange{min(a.r.Min, e.Count), max(a.r.Max, e.Count)}
		}
	}
	if len(lacking) > 0 {
		p.notes = append(p.notes, fmt.Sprintf("no thread roles: no list in %s", strings.Join(lacking, ", ")))
		return
	}
	if len(order) > MaxThreadRoles {
		p.notes = append(p.notes, fmt.Sprintf("the union has %d stacks, so the baseline keeps %d", len(order), MaxThreadRoles))
		order = order[:MaxThreadRoles]
	}
	for _, stack := range order {
		a := counts[stack]
		p.roles = append(p.roles, proposedRole{a.role, stack, a.r, a.in, with})
	}
}

// proposeRanges sets each range that every crash and stats source has a value for, from
// the value of a crash and each sample of a stats result. A stacks or core source gives
// no ranges. It notes each item that a source lacks, and that all sources are crashes
// (decision 5).
func (p *proposal) proposeRanges() {
	if !slices.ContainsFunc(p.srcs, (*recordSource).givesRanges) {
		p.notes = append(p.notes, "no range of threads, resident memory, or open files: stacks and core results have none")
		return
	}
	for _, it := range rangeItems {
		var all []int
		var lacking []string
		for _, s := range p.srcs {
			if !s.givesRanges() {
				continue
			}
			v := s.values(it.item)
			if len(v) == 0 {
				lacking = append(lacking, s.ID)
			}
			all = append(all, v...)
		}
		if len(lacking) > 0 {
			p.notes = append(p.notes, fmt.Sprintf("no range of %s: no value in %s", it.what, strings.Join(lacking, ", ")))
			continue
		}
		p.ranges = append(p.ranges, proposedRange{it.key, it.what, it.unit, countRange{slices.Min(all), slices.Max(all)}})
	}
	if !slices.ContainsFunc(p.srcs, func(s *recordSource) bool { return s.Kind != "" }) {
		p.notes = append(p.notes, "all sources are crashes. Ranges from stats results are better, because a crash shows the process in a bad state")
	}
}

func (p *proposal) object(o RecordOptions, recorder string) *unstructured.Unstructured {
	first, sel := p.srcs[0], p.selector()
	build := map[string]any{"id": analyse.Clip(first.Build.ID)}
	for k, v := range map[string]string{"module": first.Build.Module, "version": first.Build.Version, "revision": first.Build.Revision} {
		if v != "" {
			build[k] = analyse.Clip(v)
		}
	}
	if first.Build.Modified {
		build["modified"] = true
	}
	mapped := make([]any, 0, len(p.mapped))
	for _, f := range p.mapped {
		e := map[string]any{"path": f.path}
		if f.buildID != "" {
			e["buildID"] = f.buildID
		}
		mapped = append(mapped, e)
	}
	r := func(c countRange) map[string]any { return map[string]any{"min": int64(c.Min), "max": int64(c.Max)} }
	sources := make([]any, len(p.srcs))
	for i, s := range p.srcs {
		sources[i] = s.ID
	}
	expected := map[string]any{"image": digest(first.ImageID), "build": build}
	if len(mapped) > 0 {
		expected["mapped"] = mapped
	}
	if p.exec != nil {
		expected["execMemory"] = map[string]any{"noFile": r(p.exec[0]), "deleted": r(p.exec[1]), "memfd": r(p.exec[2])}
	}
	spec := map[string]any{
		"selector": map[string]any{"kind": sel.Kind, "name": sel.Name, "container": sel.Container},
		"recorder": recorder,
		"sources":  sources,
		"expected": expected,
	}
	if len(p.ranges) > 0 {
		ranges := map[string]any{}
		for _, pr := range p.ranges {
			ranges[pr.key] = r(pr.r)
		}
		spec["expected"].(map[string]any)["ranges"] = ranges
	}
	if len(p.hot) > 0 {
		hot := make([]any, len(p.hot))
		for i, n := range p.hot {
			hot[i] = n.name
		}
		spec["expected"].(map[string]any)["hotFunctions"] = hot
	}
	if len(p.roles) > 0 {
		roles := make([]any, len(p.roles))
		for i, e := range p.roles {
			roles[i] = map[string]any{"role": e.role, "stack": e.stack, "count": r(e.r)}
		}
		spec["expected"].(map[string]any)["threadRoles"] = roles
	}
	if len(p.names) > 0 {
		names := map[string]any{}
		for _, kind := range []string{"env", "args"} {
			var list []any
			for _, n := range p.names {
				if n.kind == kind {
					list = append(list, n.name)
				}
			}
			if list != nil {
				names[kind] = list
			}
		}
		spec["expected"].(map[string]any)["names"] = names
	}
	if o.Replaces != "" {
		spec["replaces"] = o.Replaces
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Resource.Group + "/" + Resource.Version, "kind": "InspectBaseline",
		"metadata": map[string]any{"name": o.Name, "namespace": o.Namespace},
		"spec":     spec,
	}}
}

// text is the proposal for the approver. A file that is not in every source has a mark.
func (p *proposal) text(o RecordOptions, recorder string) string {
	first, n := p.srcs[0], len(p.srcs)
	var b strings.Builder
	ids := make([]string, n)
	for i, s := range p.srcs {
		ids[i] = s.ID
	}
	fmt.Fprintf(&b, "PROPOSAL %s/%s, recorded by %s, from %d sources: %s\n", o.Namespace, o.Name, analyse.Clip(recorder), n, strings.Join(ids, ", "))
	fmt.Fprintf(&b, "SELECTOR %s\n", p.selector())
	fmt.Fprintf(&b, "IMAGE    %s\n", digest(first.ImageID))
	build := analyse.Clip(first.Build.ID)
	for _, v := range []string{first.Build.Module, first.Build.Version, first.Build.Revision} {
		if v != "" {
			build += ", " + analyse.Clip(v)
		}
	}
	fmt.Fprintf(&b, "BUILD    %s\n", build)
	if p.exec != nil {
		fmt.Fprintf(&b, "EXEC     regions with no file %d to %d, of a deleted file %d to %d, of a memfd %d to %d\n",
			p.exec[0].Min, p.exec[0].Max, p.exec[1].Min, p.exec[1].Max, p.exec[2].Min, p.exec[2].Max)
	}
	if len(p.ranges) > 0 {
		var parts []string
		for _, pr := range p.ranges {
			parts = append(parts, fmt.Sprintf("%s %d to %d%s", pr.what, pr.r.Min, pr.r.Max, pr.unit))
		}
		fmt.Fprintf(&b, "RANGES   %s\n", strings.Join(parts, ", "))
	}
	for _, n := range p.notes {
		fmt.Fprintf(&b, "NOTE     %s\n", n)
	}
	if o.Replaces != "" {
		fmt.Fprintf(&b, "REPLACES %s\n", o.Replaces)
	}
	if len(p.hot) > 0 {
		var parts []string
		for _, n := range p.hot {
			parts = append(parts, n.name)
		}
		fmt.Fprintf(&b, "HOT      %s\n", strings.Join(parts, ", "))
	}
	if len(p.roles) > 0 {
		b.WriteString("ROLES    A mark shows a stack that is not in every source with a list.\n")
		for _, e := range p.roles {
			line := fmt.Sprintf("  %s  %s  %d to %d", e.role, e.stack, e.r.Min, e.r.Max)
			if e.in < e.with {
				line += fmt.Sprintf("  in %d of %d sources", e.in, e.with)
			}
			b.WriteString(line + "\n")
		}
	}
	if len(p.names) > 0 {
		b.WriteString("NAMES    A mark shows a name that is not in every source with a list.\n")
		for _, n := range p.names {
			line := "  " + n.name
			if n.in < n.with {
				line += fmt.Sprintf("  in %d of %d sources", n.in, n.with)
			}
			b.WriteString(line + "\n")
		}
	}
	fmt.Fprintf(&b, "MAPPED   %d files. A mark shows a file that is not in every source.\n", len(p.mapped))
	for _, f := range p.mapped {
		line := "  " + f.path + "  " + cmp.Or(f.buildID, f.none, "no build ID")
		if f.in < p.withMapped {
			line += fmt.Sprintf("  in %d of %d sources with a mapped list", f.in, p.withMapped)
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
