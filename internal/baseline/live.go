package baseline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/benkelly/corectx/internal/live"
)

// maxStatsBytes bounds the read of one stats.json. 31 samples of under 200 bytes each
// hold about 6 KiB.
const maxStatsBytes = 1 << 20

// Sample is one sample of the stats.json of a stats result.
type Sample struct {
	Threads int   `json:"threads"`
	RSSKB   int64 `json:"rssKB"`
	Files   *int  `json:"files"`
}

// readAtMost reads one file of a result, and fails when it holds more than limit bytes.
func readAtMost(ctx context.Context, src SourceReader, key, name string, limit int) ([]byte, error) {
	r, err := src.Open(ctx, key, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("%s is over %d MiB", name, limit>>20)
	}
	return raw, nil
}

// ReadLive reads the meta.json of a live result, and the stats.json of a stats result,
// each with a size limit. The caller checks the kind and the namespace. A stats.json with
// no samples gives no values. A stacks or core result gives its mapped list and its count
// of executable memory.
func ReadLive(ctx context.Context, src SourceReader, id string) (*CrashMeta, error) {
	if !live.IDPattern.MatchString(id) {
		return nil, fmt.Errorf("bad live ID %q", id)
	}
	raw, err := readAtMost(ctx, src, "live/"+id, "meta.json", maxMetaBytes)
	if err != nil {
		return nil, fmt.Errorf("live result %s: %w", id, err)
	}
	var m live.ResultMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("live result %s: bad meta.json: %w", id, err)
	}
	analyse.CleanStoredNames(m.Names)
	c := &CrashMeta{Namespace: m.Namespace, Container: m.Container, ImageID: m.ImageID, Owner: m.Owner, Build: m.Build,
		Mapped: m.Mapped, MappedMore: m.MappedMore, ExecMemory: m.ExecMemory, Names: m.Names, HotFunctions: CleanList(m.HotFunctions),
		ThreadRoles: CleanRoles(m.ThreadRoles), ProfileSamples: m.Samples, Kind: analyse.Clip(m.Kind)}
	if c.Kind != "stats" {
		return c, nil
	}
	if raw, err = readAtMost(ctx, src, "live/"+id, "stats.json", maxStatsBytes); err != nil {
		return nil, fmt.Errorf("live result %s: %w", id, err)
	}
	var s struct {
		Samples []Sample `json:"samples"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("live result %s: bad stats.json: %w", id, err)
	}
	c.Samples = s.Samples
	return c, nil
}

// CleanList cleans names from a target and drops blanks. Nil stays nil, so a missing list
// stays missing.
func CleanList(in []string) []string {
	if in == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, n := range in {
		p := analyse.Clip(n)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// CleanRoles cleans the role and the stack summary of each group. Nil stays nil.
func CleanRoles(in []analyse.RoleCount) []analyse.RoleCount {
	if in == nil {
		return nil
	}
	out := make([]analyse.RoleCount, len(in))
	for i, e := range in {
		out[i] = analyse.RoleCount{Role: analyse.Clip(e.Role), Stack: analyse.Clip(e.Stack), Count: e.Count, App: e.App}
	}
	return out
}

// full reports whether a stats result ran with full: only then does it copy the
// executable and count open files.
func (m *CrashMeta) full() bool {
	return m.Build != nil && (m.Build.ID != "" || m.Build.None != live.StatsNoExe)
}

// givesRanges reports whether a result has range values: a crash or a stats result. A
// stacks or core result has none.
func (m *CrashMeta) givesRanges() bool { return m.Kind == "" || m.Kind == "stats" }

// values returns the values of a range item: the one value of a crash, or each sample of a
// stats result. Resident memory is in MiB.
func (m *CrashMeta) values(item string) []int {
	if m.Kind != "stats" {
		var v *int
		switch item {
		case "threads":
			v = m.Threads
		case "rss":
			if m.RSSKB != nil {
				v = new(int(RSSMiB(*m.RSSKB)))
			}
		case "files":
			v = m.Files
		}
		if v == nil {
			return nil
		}
		return []int{*v}
	}
	var vs []int
	for _, s := range m.Samples {
		switch item {
		case "threads":
			vs = append(vs, s.Threads)
		case "rss":
			vs = append(vs, int(RSSMiB(s.RSSKB)))
		case "files":
			if s.Files != nil {
				vs = append(vs, *s.Files)
			}
		}
	}
	return vs
}
