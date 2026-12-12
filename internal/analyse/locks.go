package analyse

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// LockCommands are the gdb commands that read the lock owners of a C process. In a futex
// wait, the first argument register holds the address of the mutex. __owner, the third
// int of a glibc pthread_mutex_t on amd64 and arm64, is the LWP of the owner.
func LockCommands() []string {
	return []string{
		"info sharedlibrary",
		`thread apply all -q -s printf "corectx-lock amd64 %d %d %d\n", $_thread, $orig_rax, $orig_rax == 202 ? ((int*)$rdi)[2] : 0`,
		`thread apply all -q -s printf "corectx-lock arm64 %d %d %d\n", $_thread, $x8, $x8 == 98 ? ((int*)$x0)[2] : 0`,
	}
}

// crashCommands are the gdb commands for a C core.
func crashCommands() []string {
	return append(LockCommands(), "thread apply all bt")
}

var (
	gdbLWP   = regexp.MustCompile(`\(LWP (\d+)\)`)
	gdbLock  = regexp.MustCompile(`^corectx-lock (amd64|arm64) (\d+) (-?\d+) (-?\d+)$`)
	gdbGlibc = regexp.MustCompile(`^0x[0-9a-f]+\s+0x[0-9a-f]+\s.*/libc\.so\.6$`)
	futex    = map[string]string{"amd64": "202", "arm64": "98"}
	// glibc's own lock function, which sits within the top frames of a mutex wait:
	// futex_wait, __lll_lock_wait, lll_mutex_lock_optimized, then this one.
	glibcLock   = regexp.MustCompile(`^(__GI_)?_{0,3}pthread_mutex_(timed|clock)?lock(64)?$`)
	glibcRWLock = regexp.MustCompile(`^(__GI_)?_{0,3}pthread_rwlock_(timed|clock)?(rd|wr)lock(64)?$`)
	// The Go lock functions call only the runtime, so their depth is not limited.
	goLock = regexp.MustCompile(`^(internal/)?sync\.\(\*(Mutex\)\.Lock|RWMutex\)\.R?Lock)$`)
)

const maxLockFrame = 4

// lockWait reports whether t waits in glibc's mutex or rwlock function, in frames 0 to
// maxLockFrame, or in a Go sync lock.
func lockWait(t Thread) bool {
	return slices.ContainsFunc(t.Frames, func(f Frame) bool {
		return f.Index <= maxLockFrame && (glibcLock.MatchString(f.Func) || glibcRWLock.MatchString(f.Func)) ||
			goLock.MatchString(f.Func)
	})
}

// readLocks sets LockOwner for each thread in a glibc mutex lock, if gdb ran the lock
// commands: the LWP of the owner, or -1 if the owner is not read.
func readLocks(out string, threads []Thread) {
	owners := map[string]int{}
	ran, glibc := false, false
	for _, line := range strings.Split(out, "\n") {
		if m := gdbLock.FindStringSubmatch(line); m != nil {
			ran = true
			if n, _ := strconv.Atoi(m[4]); m[3] == futex[m[1]] && n > 0 {
				owners[m[2]] = n
			}
		}
		glibc = glibc || gdbGlibc.MatchString(line)
	}
	if !ran {
		return
	}
	for i, t := range threads {
		if !slices.ContainsFunc(t.Frames, func(f Frame) bool { return f.Index <= maxLockFrame && glibcLock.MatchString(f.Func) }) {
			continue
		}
		threads[i].LockOwner = -1
		if n, ok := owners[t.ID]; ok && glibc {
			threads[i].LockOwner = n
		}
	}
}

func threadIDs(ids []string) string {
	if len(ids) == 1 {
		return "thread " + ids[0]
	}
	return "threads " + shortIDs(ids)
}

// locks describes the lock waits: each cycle first, then each waiter with its owner.
func (c *Crash) locks() []string {
	num := func(id string) int { n, _ := strconv.Atoi(id); return n }
	byLWP, next, owner := map[int]string{}, map[string]string{}, map[string]int{}
	var waiters []string
	for _, t := range c.Threads {
		if t.LWP > 0 {
			byLWP[t.LWP] = t.ID
		}
	}
	for _, t := range c.Threads {
		if t.LockOwner != 0 {
			waiters = append(waiters, t.ID)
			owner[t.ID] = t.LockOwner
		}
		if id, ok := byLWP[t.LockOwner]; ok {
			next[t.ID] = id
		}
	}
	slices.SortFunc(waiters, func(a, b string) int { return num(a) - num(b) })

	var lines []string
	inCycle := map[string]bool{}
	for _, start := range waiters {
		seen := map[string]bool{}
		id := start
		for id != "" && !seen[id] && !inCycle[id] {
			seen[id] = true
			id = next[id]
		}
		if id == "" || inCycle[id] {
			continue // the path ends, or joins a cycle that is already named
		}
		cycle, low := []string{id}, 0
		for n := next[id]; n != id; n = next[n] {
			if num(n) < num(cycle[low]) {
				low = len(cycle)
			}
			cycle = append(cycle, n)
		}
		cycle = append(cycle[low:], cycle[:low]...)
		for _, n := range cycle {
			inCycle[n] = true
		}
		if len(cycle) == 1 {
			lines = append(lines, "thread "+cycle[0]+" waits for a mutex that it holds")
		} else {
			lines = append(lines, "cycle: thread "+strings.Join(append(cycle, cycle[0]), " → thread "))
		}
	}

	// Groups of waiters with the same owner, in the order of their lowest thread.
	var texts []string
	groups := map[string][]string{}
	for _, w := range waiters {
		if inCycle[w] {
			continue
		}
		text := ", owner not read: corectx reads it from glibc, in a futex wait"
		if id, ok := next[w]; ok {
			text = " for thread " + id
		} else if owner[w] > 0 {
			text = fmt.Sprintf(" for LWP %d, not in the core", owner[w])
		}
		if groups[text] == nil {
			texts = append(texts, text)
		}
		groups[text] = append(groups[text], w)
	}
	for _, text := range texts {
		verb := " waits"
		if len(groups[text]) > 1 {
			verb = " wait"
		}
		lines = append(lines, threadIDs(groups[text])+verb+text)
	}
	return lines
}
