package analyse

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	maxGroups    = 20
	maxOwnFrames = 3
)

const (
	rankCrashing = iota
	rankLock
	rankOwn
	rankRuntime
)

// Group is a set of threads with the same stack.
type Group struct {
	Count int
	IDs   []string // thread numbers for C, goroutine IDs for Go
	Rank  int
	Role  string
	Stack string
	App   bool // application code, from own
}

// RoleCount is one group stored for a baseline: the role, the stack summary, the count,
// and whether the stack has application code.
type RoleCount struct {
	Role  string `json:"role"`
	Stack string `json:"stack"`
	Count int    `json:"count"`
	App   bool   `json:"app,omitempty"`
}

// own reports whether f is application code and not runtime or library code.
func (c *Crash) own(f Frame) bool {
	if c.Runtime == "go" {
		pkg, _, nested := strings.Cut(f.Func, "/")
		if nested {
			return strings.Contains(pkg, ".") // standard library paths have no dot in the first element
		}
		return strings.HasPrefix(f.Func, "main.")
	}
	for _, p := range []string{"./", "../", "/usr/"} {
		if strings.HasPrefix(f.File, p) {
			return false
		}
	}
	return f.File != ""
}

// summary shows the call into library code, then up to maxOwnFrames frames of application code.
func (c *Crash) summary(t Thread) string {
	var parts []string
	ownFrames := 0
	for i, f := range t.Frames {
		if !c.own(f) {
			continue
		}
		if ownFrames == 0 && i > 0 {
			parts = append(parts, t.Frames[i-1].Func)
		}
		parts = append(parts, f.Func)
		if ownFrames++; ownFrames == maxOwnFrames {
			break
		}
	}
	if len(parts) == 0 {
		for _, f := range t.Frames[:min(len(t.Frames), maxOwnFrames)] {
			parts = append(parts, f.Func)
		}
	}
	return strings.Join(parts, " → ")
}

func (c *Crash) rank(t Thread) (int, string) {
	if t.Crashing {
		return rankCrashing, "crashing"
	}
	if lockWait(t) {
		return rankLock, "lock wait"
	}
	role := t.State
	if role == "" {
		role = "other"
	}
	if !slices.ContainsFunc(t.Frames, c.own) {
		return rankRuntime, role
	}
	return rankOwn, role
}

// Groups merges threads with the same state and stack, most important first.
func (c *Crash) Groups() []Group {
	index := map[string]int{}
	var groups []Group
	for _, t := range c.Threads {
		key := fmt.Sprint(t.Crashing, t.State, t.Frames)
		if i, ok := index[key]; ok {
			groups[i].Count++
			groups[i].IDs = append(groups[i].IDs, t.ID)
			continue
		}
		rank, role := c.rank(t)
		index[key] = len(groups)
		groups = append(groups, Group{Count: 1, IDs: []string{t.ID}, Rank: rank, Role: role, Stack: c.summary(t),
			App: slices.ContainsFunc(t.Frames, c.own)})
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Rank != groups[j].Rank {
			return groups[i].Rank < groups[j].Rank
		}
		return groups[i].Count > groups[j].Count
	})
	return groups
}

// ThreadRoles returns the groups a baseline stores, at most maxGroups. Role and stack are
// cleaned. App comes from own.
func (c *Crash) ThreadRoles() []RoleCount {
	var out []RoleCount
	for _, g := range c.Groups() {
		if len(out) == maxGroups {
			break
		}
		role, stack := Clip(g.Role), Clip(g.Stack)
		if role == "" || role == "crashing" || stack == "" {
			continue
		}
		out = append(out, RoleCount{Role: role, Stack: stack, Count: g.Count, App: g.App})
	}
	return out
}

// Where names the crash site: the first application frame of the crashing thread.
func (c *Crash) Where() string {
	for _, t := range c.Threads {
		if !t.Crashing || len(t.Frames) == 0 {
			continue
		}
		f := t.Frames[0]
		for _, o := range t.Frames {
			if c.own(o) {
				f = o
				break
			}
		}
		if f.File == "" {
			return f.Func + "()"
		}
		return fmt.Sprintf("%s:%d %s()", filepath.Base(f.File), f.Line, f.Func)
	}
	if _, n, ok := c.deadlocked(); ok {
		return fmt.Sprintf("possible deadlock: all %d goroutines with application code wait", n)
	}
	return "unknown: no thread or goroutine marked as crashing"
}

// blocking lists the Go wait states that no timer, I/O, or system call ends. "select" is
// not in the list, because its state does not show whether one case is a timer.
var blocking = map[string]bool{
	"chan receive": true, "chan send": true, "chan receive (nil chan)": true, "chan send (nil chan)": true,
	"select (no cases)": true, "semacquire": true, "sync.Cond.Wait": true, "sync.Mutex.Lock": true,
	"sync.RWMutex.Lock": true, "sync.RWMutex.RLock": true, "sync.WaitGroup.Wait": true,
}

// runtimeIdle lists the states of the runtime's own goroutines that wait for work.
var runtimeIdle = map[string]bool{
	"force gc (idle)": true, "GC sweep wait": true, "GC scavenge wait": true, "finalizer wait": true,
	"cleanup wait": true, "GOMAXPROCS updater (idle)": true, "GC worker (idle)": true, "GC worker (active)": true,
}

// canWake reports whether t can run again with no other goroutine: it runs, waits for
// I/O, a timer, or a system call, or waits in a select. A dead goroutine of an extra M
// shows only runtime.goexit and no state.
func canWake(t Thread) bool {
	dead := t.State == "" && len(t.Frames) == 1 && t.Frames[0].Func == "runtime.goexit"
	return !blocking[t.State] && !runtimeIdle[t.State] && !dead
}

type waitCount struct {
	State string
	N     int
}

// waits counts the wait states of the goroutines with application code, most first.
// n is the number of those goroutines. blocked tells whether each one blocks, and no
// goroutine, also one with no application code, can wake.
func (c *Crash) waits() (waits []waitCount, n int, blocked bool) {
	index := map[string]int{}
	blocked = true
	for _, t := range c.Threads {
		blocked = blocked && !canWake(t)
		if !slices.ContainsFunc(t.Frames, c.own) {
			continue
		}
		n++
		blocked = blocked && blocking[t.State]
		if t.State == "" {
			continue
		}
		if i, ok := index[t.State]; ok {
			waits[i].N++
			continue
		}
		index[t.State] = len(waits)
		waits = append(waits, waitCount{t.State, 1})
	}
	sort.Slice(waits, func(i, j int) bool {
		if waits[i].N != waits[j].N {
			return waits[i].N > waits[j].N
		}
		return waits[i].State < waits[j].State
	})
	return waits, n, blocked && n > 0
}

// deadlocked tells whether a Go crash looks like a deadlock: no goroutine crashed, and
// each goroutine with application code blocks. It proves no cycle. If no goroutine
// crashed, it also gives the waits.
func (c *Crash) deadlocked() ([]waitCount, int, bool) {
	if c.Runtime != "go" || slices.ContainsFunc(c.Threads, func(t Thread) bool { return t.Crashing }) {
		return nil, 0, false
	}
	return c.waits()
}

func writeWaits(b *strings.Builder, waits []waitCount) {
	for i, w := range waits {
		label := "WAITS"
		if i > 0 {
			label = ""
		}
		fmt.Fprintf(b, "%-8s %d %s\n", label, w.N, w.State)
	}
}

// Card renders the crash as Markdown.
func (c *Crash) Card() string {
	groups := c.Groups()
	var b strings.Builder
	b.WriteString("# corectx crash card\n\n```text\n")
	fmt.Fprintf(&b, "CRASH    %s in %s (%s)\n", c.Signal, c.Process, c.Runtime)
	if !c.Time.IsZero() {
		fmt.Fprintf(&b, "WHEN     %s\n", c.Time.UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	if c.Pod != "" {
		fmt.Fprintf(&b, "POD      %s\n", c.Pod)
	}
	if c.Node != "" {
		fmt.Fprintf(&b, "NODE     %s\n", c.Node)
	}
	if c.Image != "" {
		fmt.Fprintf(&b, "IMAGE    %s\n", c.Image)
	}
	if c.Build != nil {
		fmt.Fprintf(&b, "BUILD    %s\n", c.Build.Line())
	}
	fmt.Fprintf(&b, "WHERE    %s\n", c.Where())
	waits, _, _ := c.deadlocked()
	writeWaits(&b, waits)
	c.writeLocks(&b)
	c.writeGroups(&b, groups)
	b.WriteString("```\n")
	return b.String()
}

// writeLocks writes the LOCKS lines, if gdb read the lock waits.
func (c *Crash) writeLocks(b *strings.Builder) {
	label := "LOCKS"
	for _, l := range c.locks() {
		fmt.Fprintf(b, "%-8s %s\n", label, l)
		label = ""
	}
}

// writeGroups writes the THREADS line and one line for each group of equal stacks.
func (c *Crash) writeGroups(b *strings.Builder, groups []Group) {
	fmt.Fprintf(b, "THREADS  %d total → %d unique stacks\n", len(c.Threads), len(groups))
	for _, g := range groups[:min(len(groups), maxGroups)] {
		count := fmt.Sprint(g.Count)
		if g.Count > 1 {
			count = "×" + count
		}
		fmt.Fprintf(b, "  %-5s %-22s %s  [ids: %s]\n", count, g.Role, g.Stack, shortIDs(g.IDs))
	}
	if n := len(groups) - maxGroups; n > 0 {
		fmt.Fprintf(b, "  … %d more unique stacks\n", n)
	}
}

func shortIDs(ids []string) string {
	if len(ids) <= 3 {
		return strings.Join(ids, " ")
	}
	return fmt.Sprintf("%s +%d", strings.Join(ids[:3], " "), len(ids)-3)
}

// SnapshotCard renders the stacks of a running process as Markdown. No thread crashed, so
// it has no WHERE line. notes are extra lines, such as the reason for the process choice.
func (c *Crash) SnapshotCard(pause time.Duration, notes []string) string {
	var b strings.Builder
	b.WriteString("# corectx snapshot card\n\n```text\n")
	fmt.Fprintf(&b, "SNAPSHOT stacks of %s (%s)\n", c.Process, c.Runtime)
	if !c.Time.IsZero() {
		fmt.Fprintf(&b, "WHEN     %s\n", c.Time.UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	if c.Pod != "" {
		fmt.Fprintf(&b, "POD      %s\n", c.Pod)
	}
	if c.Node != "" {
		fmt.Fprintf(&b, "NODE     %s\n", c.Node)
	}
	if c.Image != "" {
		fmt.Fprintf(&b, "IMAGE    %s\n", c.Image)
	}
	if c.Build != nil {
		fmt.Fprintf(&b, "BUILD    %s\n", c.Build.Line())
	}
	fmt.Fprintf(&b, "PAUSE    %d ms\n", pause.Milliseconds())
	for _, n := range notes {
		b.WriteString(n + "\n")
	}
	if c.Runtime == "go" {
		waits, _, _ := c.waits()
		writeWaits(&b, waits)
	}
	c.writeLocks(&b)
	c.writeGroups(&b, c.Groups())
	b.WriteString("```\n")
	return b.String()
}

// LibDirs lists every folder under sysroot, for the solib-search-path of gdb.
func LibDirs(sysroot string) string { return libDirs(sysroot) }
