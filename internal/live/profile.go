package live

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

// Perf is what perf script printed, folded: each stack from the root to the leaf, joined
// by ";", with its number of samples.
type Perf struct {
	Folded  map[string]int
	Self    map[string]int // samples of each leaf function
	Samples int
	Short   int // samples with 2 frames or fewer
	Unnamed int // samples whose leaf has no symbol
}

var symOffset = regexp.MustCompile(`\+0x[0-9a-f]+$`)

// ParsePerf reads the output of perf script for one process. A sample starts with a line
// that names the event, then one line for each frame, innermost first: address, symbol
// with its offset, and the module in parentheses. Symbols are text from the target.
func ParsePerf(comm, out string) Perf {
	p := Perf{Folded: map[string]int{}, Self: map[string]int{}}
	var frames []string
	in := false
	flush := func() {
		if in && len(frames) > 0 {
			p.Samples++
			if len(frames) <= 2 {
				p.Short++
			}
			if strings.HasPrefix(frames[0], "[") {
				p.Unnamed++
			}
			p.Self[frames[0]]++
			parts := []string{frameName(comm)}
			for i := len(frames) - 1; i >= 0; i-- {
				parts = append(parts, frames[i])
			}
			p.Folded[strings.Join(parts, ";")]++
		}
		frames, in = nil, false
	}
	for line := range strings.Lines(out) {
		l := strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(l, "\t") && in:
			_, rest, _ := strings.Cut(strings.TrimSpace(l), " ")
			sym, module := rest, ""
			if i := strings.LastIndex(rest, " ("); i >= 0 && strings.HasSuffix(rest, ")") {
				sym, module = rest[:i], rest[i+2:len(rest)-1]
			}
			sym = symOffset.ReplaceAllString(sym, "")
			if sym == "[unknown]" || sym == "" {
				sym = "[unknown]"
				if module != "" && module != "[unknown]" {
					sym = "[" + path.Base(module) + "]"
				}
			}
			frames = append(frames, frameName(sym))
		case strings.Contains(l, "cpu-clock:") && !strings.HasPrefix(l, "\t"):
			flush()
			in = true
		default:
			flush() // a blank line, or a warning of perf
		}
	}
	flush()
	return p
}

// frameName cleans a symbol from the target, and keeps the ";" of the folded format free.
func frameName(s string) string { return strings.ReplaceAll(clip(s), ";", ":") }

// ProfileOptions control one CPU profile.
type ProfileOptions struct {
	Seconds int
	Run     Debugger // runs perf record, then perf script
	Copy    func(pid int, dir string) (exe string, maps []byte, skipped []Skip, err error)
	Dir     string
	// Deadline is the end of the Job. Zero means no deadline.
	Deadline time.Time
}

// Profile picks the process of a container, and samples it with perf.
func Profile(ctx context.Context, proc fs.FS, containerID, process string, o ProfileOptions, m ResultMeta) (map[string][]byte, string, error) {
	pids, err := ContainerPIDs(proc, containerID)
	if err != nil {
		return nil, "", err
	}
	var procs []Proc
	for _, pid := range pids {
		if p, err := ReadProc(proc, pid); err == nil {
			procs = append(procs, p)
		}
	}
	chosen, reason, err := PickProcess(procs, process)
	if err != nil {
		return nil, "", err
	}
	return ProfilePID(ctx, proc, chosen.PID, chosen.Start, reason, o, m)
}

// ProfilePID samples one process with perf record, reads the stacks with perf script and
// the copy of the mapped files, and builds the card and profile.folded. perf never stops
// the process.
func ProfilePID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o ProfileOptions, m ResultMeta) (map[string][]byte, string, error) {
	same := func(when string) (Proc, error) {
		p, err := ReadProc(proc, pid)
		if err != nil || p.Start != start {
			return p, fmt.Errorf("pid %d has another start time %s: the process ended, and the PID may name another process now", pid, when)
		}
		return p, nil
	}
	before, err := same("at the start of the profile")
	if err != nil {
		return nil, "", err
	}
	sysroot, data := o.Dir+"/sysroot", o.Dir+"/perf.data"
	if _, _, _, err := o.Copy(pid, sysroot); err != nil {
		return nil, "", fmt.Errorf("copy of the mapped files: %w", err)
	}
	if _, err := same("after the copy, so perf did not start"); err != nil {
		return nil, "", err
	}
	// -N: no build-id cache under $HOME.
	if _, err := o.Run(ctx, "perf", []string{"record", "-q", "-e", "cpu-clock", "-F", "99", "-g", "-N",
		"-p", strconv.Itoa(pid), "-o", data, "--", "sleep", strconv.Itoa(o.Seconds)}, ""); err != nil {
		return nil, "", fmt.Errorf("perf record: %w", err)
	}
	if _, err := same("after perf record"); err != nil {
		return nil, "", err
	}
	out, err := o.Run(ctx, "perf", []string{"script", "-i", data, "--symfs", sysroot}, "")
	if err != nil {
		return nil, "", fmt.Errorf("perf script: %w", err)
	}
	stdout, _ := splitStderr(out)
	p := ParsePerf(before.Comm, stdout)
	m.Build = readBuild(ctx, copiedExe(proc, pid, sysroot), o.Deadline)

	var b strings.Builder
	b.WriteString("# corectx profile card\n\n```text\n")
	fmt.Fprintf(&b, "PROFILE  cpu of %s (pid %d) in %s/%s\n", before.Comm, pid, m.Namespace, m.Pod)
	if m.Time != "" {
		fmt.Fprintf(&b, "WHEN     %s\n", m.Time)
	}
	fmt.Fprintf(&b, "BUILD    %s\n", m.Build.Line())
	fmt.Fprintf(&b, "SAMPLES  %d in %d s at 99 Hz\n", p.Samples, o.Seconds)
	fmt.Fprintf(&b, "WHY      %s\n", reason)
	if p.Samples == 0 {
		b.WriteString("NOTE     perf recorded no samples: the process did not use the CPU\n")
	}
	if p.Samples > 0 && p.Short*2 >= p.Samples {
		b.WriteString("NOTE     most stacks have 2 frames or fewer: the code may have no frame pointers. Build C and C++ with -fno-omit-frame-pointer\n")
	}
	if p.Samples > 0 && p.Unnamed*2 >= p.Samples {
		b.WriteString("NOTE     most samples have no symbols: the binary may be stripped, for Go with -ldflags=\"-s -w\"\n")
	}
	pct := func(n int) float64 { return float64(n) * 100 / float64(max(p.Samples, 1)) }
	b.WriteString("TOP STACKS\n")
	stacks := byCount(p.Folded)
	for _, s := range stacks[:min(len(stacks), 20)] {
		frames := strings.Split(s, ";")[1:] // without the process name
		fmt.Fprintf(&b, "  %5.1f%%  %s\n", pct(p.Folded[s]), strings.Join(frames[max(0, len(frames)-5):], " → "))
	}
	b.WriteString("TOP FUNCTIONS (own samples)\n")
	self := byCount(p.Self)
	m.HotFunctions = hotNames(p, self)
	m.Samples = p.Samples
	for _, f := range self[:min(len(self), 10)] {
		fmt.Fprintf(&b, "  %5.1f%%  %s\n", pct(p.Self[f]), f)
	}
	b.WriteString("```\n")

	var folded strings.Builder
	for _, s := range stacks {
		fmt.Fprintf(&folded, "%s %d\n", s, p.Folded[s])
	}
	summary := fmt.Sprintf("cpu of %s (pid %d): %d samples", before.Comm, pid, p.Samples)
	if len(self) > 0 {
		summary += fmt.Sprintf(", top function %s (%.1f%%)", self[0], pct(p.Self[self[0]]))
	}
	m.Summary = summary
	meta, _ := json.Marshal(m)
	return map[string][]byte{"card.md": []byte(b.String()), "meta.json": meta, "profile.folded": []byte(folded.String())}, summary, nil
}

// hotSharePercent is the least share of the samples of a profile that makes a function
// hot. Below it, one stray sample can put a function in the list.
const hotSharePercent = 5

// hotNames keeps the functions with at least hotSharePercent of the samples as their own,
// at most 10, cleaned. ranked has the most samples first, and the order stays.
func hotNames(p Perf, ranked []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range ranked {
		if p.Self[f]*100 < p.Samples*hotSharePercent {
			break
		}
		n := analyse.Clip(f)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		if len(out) == 10 {
			break
		}
	}
	return out
}

// byCount returns the keys of m, the largest count first.
func byCount(m map[string]int) []string {
	return slices.SortedFunc(maps.Keys(m), func(a, b string) int {
		return cmp.Or(m[b]-m[a], strings.Compare(a, b))
	})
}
