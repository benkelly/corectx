package analyse

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	gdbThread  = regexp.MustCompile(`^Thread (\d+) \(`)
	gdbCurrent = regexp.MustCompile(`^\[Current thread is (\d+) `)
	gdbFrame   = regexp.MustCompile(`^#(\d+)\s+(?:0x([0-9a-f]+) (?:\[PAC\] )?in )?(.+?) \(`)
	gdbAt      = regexp.MustCompile(`.* at (.+):(\d+)$`) // last " at ": paths can contain spaces

	ansi       = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	dlvRoutine = regexp.MustCompile(`^(\*?)\s*Goroutine (\d+) - .*?(?:\[([^\]]*?)(?: \d+)?\])?$`) // drops the waitsince that dlv adds
	dlvFrame   = regexp.MustCompile(`^(\d+)\s+0x[0-9a-f]+ in (.+)$`)
	dlvAt      = regexp.MustCompile(`^at (.+):(\d+)$`)
	goWrapper  = regexp.MustCompile(`\.gowrap\d+$`)
)

// parseGDB reads the output of crashCommands, or of "thread apply all bt".
func parseGDB(out string) []Thread {
	var threads []Thread
	current := ""
	for _, line := range strings.Split(out, "\n") {
		if m := gdbCurrent.FindStringSubmatch(line); m != nil {
			current = m[1]
		} else if m := gdbThread.FindStringSubmatch(line); m != nil {
			t := Thread{ID: m[1]}
			if lwp := gdbLWP.FindStringSubmatch(line); lwp != nil {
				t.LWP, _ = strconv.Atoi(lwp[1])
			}
			threads = append(threads, t)
		} else if m := gdbFrame.FindStringSubmatch(line); m != nil && len(threads) > 0 {
			n, _ := strconv.Atoi(m[1])
			f := Frame{Index: n, Func: m[3]}
			if f.Func == "??" {
				f.Addr, _ = strconv.ParseUint(m[2], 16, 64) // no symbol: keep the address
			}
			if at := gdbAt.FindStringSubmatch(line); at != nil {
				f.File = at[1]
				f.Line, _ = strconv.Atoi(at[2])
			}
			t := &threads[len(threads)-1]
			t.Frames = append(t.Frames, f)
		}
	}
	// gdb prints no "Current thread" line for a single-thread core.
	if current == "" && len(threads) == 1 {
		current = threads[0].ID
	}
	for i := range threads {
		threads[i].Crashing = threads[i].ID == current
	}
	readLocks(out, threads)
	return threads
}

// parseDLV reads the output of "goroutines -t". A "*" marks the goroutine on the crashing thread.
func parseDLV(out string) []Thread {
	var threads []Thread
	for _, line := range strings.Split(ansi.ReplaceAllString(out, ""), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "(dlv)"))
		if m := dlvRoutine.FindStringSubmatch(line); m != nil {
			threads = append(threads, Thread{ID: m[2], Crashing: m[1] == "*", State: m[3]})
		} else if len(threads) == 0 {
			continue
		} else if m := dlvFrame.FindStringSubmatch(line); m != nil {
			t := &threads[len(threads)-1]
			n, _ := strconv.Atoi(m[1])
			t.Frames = append(t.Frames, Frame{Index: n, Func: m[2]})
		} else if m := dlvAt.FindStringSubmatch(line); m != nil {
			t := &threads[len(threads)-1]
			if n := len(t.Frames); n > 0 {
				t.Frames[n-1].File = m[1]
				t.Frames[n-1].Line, _ = strconv.Atoi(m[2])
			}
		}
	}
	// Drop compiler wrappers for "go f()" so the same f merges across call sites.
	for i := range threads {
		fs := threads[i].Frames[:0]
		for _, f := range threads[i].Frames {
			if !goWrapper.MatchString(f.Func) {
				fs = append(fs, f)
			}
		}
		threads[i].Frames = fs
	}
	return threads
}

// ParseStacks reads the stacks that gdb ("c") or dlv ("go") printed.
func ParseStacks(runtime, out string) []Thread {
	if runtime == "go" {
		return parseDLV(out)
	}
	return parseGDB(out)
}
