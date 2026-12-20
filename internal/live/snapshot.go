package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

// maxThreads is the number of threads that a snapshot keeps.
const maxThreads = 10000

// ErrTimeLimit is the error of a debugger that RunDebugger stopped at live.maxPause.
var ErrTimeLimit = errors.New("time limit")

// ErrStopped is the error of a debugger that RunDebugger stopped because its context
// ended: Kubernetes sent SIGTERM to the Job.
var ErrStopped = errors.New("stopped")

// Debugger runs one debugger command with stdin, and returns its output.
type Debugger func(ctx context.Context, name string, args []string, stdin string) (string, error)

// SnapshotOptions control one stack snapshot.
type SnapshotOptions struct {
	MaxPause time.Duration
	Run      Debugger
	// Copy prepares the files of the process for the debugger in dir: it returns the path
	// of the executable, the text of /proc/<pid>/maps that it read, and the mapped files
	// that it skipped.
	Copy func(pid int, dir string) (exe string, maps []byte, skipped []Skip, err error)
	Dir  string
	// Resume sends SIGCONT to a target that the debugger left stopped. Nil means kill(2).
	Resume func(pid int) error
	// MaxCore is live.maxCoreSize in bytes. 0 means the caller did not ask for the check.
	MaxCore int64
	// Free reads the free bytes of a folder. Nil means statfs of the folder.
	Free func(dir string) (int64, error)
	// DumpRate is live.dumpRate in bytes each second. 0 skips the pause estimate.
	DumpRate int64
	// Budget is the liveness budget of the container. 0 means the container has no probe.
	Budget time.Duration
	// Deadline is the end of the Job. Zero means no deadline.
	Deadline time.Time
	// Names is true when baselines.names is on. Only stacks and core set it.
	Names bool
}

// Snapshot picks the process of a container, and takes the stacks of all its threads.
func Snapshot(ctx context.Context, proc fs.FS, containerID, process string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	chosen, reason, err := pickIn(proc, containerID, process)
	if err != nil {
		return nil, "", err
	}
	return SnapshotPID(ctx, proc, chosen.PID, chosen.Start, reason, o, m)
}

// pickIn chooses the process of a container, and says why.
func pickIn(proc fs.FS, containerID, process string) (Proc, string, error) {
	pids, err := ContainerPIDs(proc, containerID)
	if err != nil {
		return Proc{}, "", err
	}
	var procs []Proc
	for _, pid := range pids {
		if p, err := ReadProc(proc, pid); err == nil {
			procs = append(procs, p)
		}
	}
	return PickProcess(procs, process)
}

// debugRun is what a debugger left: its output, the pause, the process before it, the
// note of settle, the maps text of the copy, and the mapped files that the copy skipped.
type debugRun struct {
	out     string
	pause   time.Duration
	before  Proc
	note    string
	maps    []byte
	skipped []Skip
}

// debugTarget runs one debugger on a process, with the guards that every stop of a
// target needs. The PID must keep its start time before the copy, before the attach, and
// after the debugger, so that the debugger never stops another process. o.Run keeps the
// time limit, and settle resumes a target that the debugger left stopped. cmd builds the
// command from the copied executable. The files go to dir.
func debugTarget(ctx context.Context, proc fs.FS, pid int, start uint64, o SnapshotOptions, dir string,
	cmd func(exe string) (name string, args []string, stdin string)) (debugRun, error) {
	same := func(when string) (Proc, error) {
		p, err := ReadProc(proc, pid)
		if err != nil || p.Start != start {
			return p, fmt.Errorf("pid %d has another start time %s: the process ended, and the PID may name another process now", pid, when)
		}
		return p, nil
	}
	var d debugRun
	before, err := same("at the start of the snapshot")
	if err != nil {
		return d, err
	}
	d.before = before
	exe, maps, skipped, err := o.Copy(pid, dir)
	if err != nil {
		return d, fmt.Errorf("copy of the mapped files: %w", err)
	}
	d.maps, d.skipped = maps, skipped
	// NOTE: a PID can still change between this read and the attach. Only a pidfd closes it.
	if _, err := same("after the copy, so the debugger did not attach"); err != nil {
		return d, err
	}
	name, args, stdin := cmd(exe)
	began := time.Now()
	out, err := o.Run(ctx, name, args, stdin)
	d.out, d.pause = out, time.Since(began)
	resume := o.Resume
	if resume == nil {
		resume = func(pid int) error { return syscall.Kill(pid, syscall.SIGCONT) }
	}
	d.note = settle(proc, pid, before, resume)
	if err != nil {
		note := d.note
		if note == "" {
			note = "The process runs on"
		}
		return d, fmt.Errorf("%w. %s", err, note)
	}
	if _, err := same("after the snapshot"); err != nil {
		return d, err
	}
	return d, nil
}

// SnapshotPID takes the stacks of all threads of one process. start is its start time
// from the choice of the process. The PID must keep it at the start, directly before the
// attach, and at the end, so that the debugger never stops another process. Every
// function name and path in the card is text from the target, so it is cleaned.
func SnapshotPID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	attachNames(proc, pid, o.Names, &m)
	rt, name := "c", "gdb"
	d, err := debugTarget(ctx, proc, pid, start, o, o.Dir, func(exe string) (string, []string, string) {
		args, stdin := []string{"-batch", "-nx", "-iex", "set auto-load off", "-iex", "set print frame-arguments none",
			"-iex", "set sysroot " + o.Dir, "-iex", "set solib-search-path " + analyse.LibDirs(o.Dir),
			"-ex", "set pagination off", "-ex", "set width 0"}, ""
		for _, c := range analyse.LockCommands() {
			args = append(args, "-ex", c)
		}
		args = append(args, "-ex", "thread apply all bt 64", exe, "-p", strconv.Itoa(pid))
		if analyse.IsGo(exe) {
			// exit asks "Would you like to kill the process? [Y/n]", and the default is yes, so
			// the answer n must follow. quit -c works only with an --accept-multiclient server.
			rt, name, args, stdin = "go", "dlv", []string{"attach", strconv.Itoa(pid), exe, "--allow-non-terminal-interactive=true"},
				"goroutines -t 50\nexit\nn\n"
		}
		return name, args, stdin
	})
	if err != nil {
		return nil, "", err
	}
	before, note, pause, skipped := d.before, d.note, d.pause, d.skipped
	m.Build = readBuild(ctx, copiedExe(proc, pid, o.Dir), o.Deadline)
	m.Mapped, m.ExecMemory, m.MappedMore = readMapped(ctx, proc, pid, d.maps, m.Build, o.Dir, skipped, o.Deadline)
	stdout, stderr := splitStderr(d.out)
	threads := analyse.ParseStacks(rt, stdout)
	if len(threads) == 0 {
		msg := strings.TrimSpace(stderr + "\n" + stdout)
		return nil, "", fmt.Errorf("%s returned no stacks: %s", name, CleanName(msg[:min(len(msg), 300)]))
	}
	total := len(threads)
	// About 540 bytes for each goroutine in make e2e-live, so crash.json stays near 5 MB.
	threads = threads[:min(total, maxThreads)]
	maps, _ := fs.ReadFile(proc, fmt.Sprintf("%d/maps", pid))
	for i := range threads {
		t := &threads[i]
		for j := range t.Frames {
			// A stripped binary has no symbols. The module and the offset still help.
			if f := &t.Frames[j]; f.Func == "??" && f.Addr != 0 {
				if mod, off, ok := ModuleOf(maps, f.Addr); ok {
					f.Func = fmt.Sprintf("?? (%s+%#x)", mod, off)
				}
			}
		}
		t.Crashing = false // a snapshot has no crashing thread
		t.ID, t.State = clip(t.ID), clip(t.State)
		for j := range t.Frames {
			t.Frames[j].Func, t.Frames[j].File = clip(t.Frames[j].Func), clip(t.Frames[j].File)
		}
	}
	when, _ := time.Parse(time.RFC3339, m.Time)
	c := &analyse.Crash{Runtime: rt, Process: before.Comm, Threads: threads, Time: when, Node: m.Node, Build: m.Build}
	if m.Pod != "" {
		c.Pod = m.Namespace + "/" + m.Pod
	}
	notes := []string{"WHY      " + reason}
	if total > maxThreads {
		notes = append(notes, fmt.Sprintf("LIMIT    the card and crash.json show the first %d of %d threads", maxThreads, total))
	}
	if n := mappedNote(&m); n != "" {
		notes = append(notes, "LIMIT    "+n)
	}
	if note != "" {
		label := "STATE    "
		if strings.Contains(note, "resumed") {
			label = "RESUMED  "
		}
		notes = append(notes, label+note)
	}
	for i, s := range skipped {
		if i == maxListed {
			notes = append(notes, fmt.Sprintf("SKIPPED  and %d more files", len(skipped)-maxListed))
			break
		}
		notes = append(notes, fmt.Sprintf("SKIPPED  %s: %s", CleanName(s.Path), CleanName(s.Reason)))
	}
	card := c.SnapshotCard(pause, notes)
	m.ThreadRoles = c.ThreadRoles()
	summary := fmt.Sprintf("stacks of %s (pid %d): %d threads, %d unique stacks, pause %d ms",
		before.Comm, pid, len(threads), len(c.Groups()), pause.Milliseconds())
	m.Summary = summary
	meta, _ := json.Marshal(m)
	crash, err := json.Marshal(c)
	if err != nil {
		return nil, "", err
	}
	return map[string][]byte{"card.md": []byte(card), "meta.json": meta, "crash.json": crash}, summary, nil
}

// RunDebugger returns a Debugger that runs in its own process group, in an empty
// folder. After maxPause it kills the whole group, and the kernel resumes the target.
func RunDebugger(maxPause time.Duration) Debugger {
	return func(ctx context.Context, name string, args []string, stdin string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, maxPause)
		defer cancel()
		// dlv shortens source paths that start with its working folder.
		dir, err := os.MkdirTemp("", "corectx-debugger-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		cmd := debuggerCmd(ctx, name, args, strings.NewReader(stdin), dir)
		// Only stdout is the result. Warnings on stderr would land inside its lines.
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		// Pdeathsig follows the OS thread that starts the child, so this goroutine keeps it.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err = cmd.Run()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("the debugger did not finish within its time limit of %s, so the Job stopped it: %w", maxPause, ErrTimeLimit)
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("the Job was stopped while the debugger ran, so it stopped the debugger: %w", ErrStopped)
		}
		if err != nil {
			msg := stderr.String() + out.String()
			return "", fmt.Errorf("%s: %w: %s", name, err, CleanName(msg[:min(len(msg), 300)]))
		}
		if stderr.Len() > 0 {
			return out.String() + stderrMark + stderr.String(), nil
		}
		return out.String(), nil
	}
}

// debuggerCmd builds the command of a debugger: its own process group, Pdeathsig on
// Linux, and a cancel that kills the whole group. The caller locks its OS thread.
func debuggerCmd(ctx context.Context, name string, args []string, stdin io.Reader, dir string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdin = dir, stdin
	cmd.SysProcAttr = debuggerAttr()
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return cmd
}

// CopyFiles copies the mapped files of pid into dir with CopyMapped. It returns the path
// of the executable for the debugger, and the maps text that the copy used.
func CopyFiles(pid int, dir string) (string, []byte, []Skip, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return "", nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, nil, err
	}
	_, skipped, err := CopyMapped(fmt.Sprintf("/proc/%d/root", pid), ParseMaps(maps), dir, DefaultLimits)
	return fmt.Sprintf("/proc/%d/exe", pid), maps, skipped, err
}

// exeLimits bound the copy of stats with full: one file of at most the BL1 hash limit,
// so that it fits the /tmp of statsScratch.
var exeLimits = Limits{File: analyse.DefaultHashLimits.Size, Total: analyse.DefaultHashLimits.Size, Files: 1}

// CopyExe copies only the executable of pid into dir with CopyMapped, for the build of
// stats with full. It returns the path of the executable, as CopyFiles does.
func CopyExe(pid int, dir string) (string, []byte, []Skip, error) {
	return copyExeOf("/proc", pid, dir)
}

func copyExeOf(procRoot string, pid int, dir string) (string, []byte, []Skip, error) {
	proc := filepath.Join(procRoot, strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return "", nil, nil, err
	}
	maps, err := os.ReadFile(filepath.Join(proc, "maps"))
	if err != nil {
		return "", nil, nil, err
	}
	only := slices.DeleteFunc(ParseMaps(maps), func(m Mapping) bool { return m.Path != exe })
	_, skipped, err := CopyMapped(filepath.Join(proc, "root"), only, dir, exeLimits)
	return filepath.Join(proc, "exe"), maps, skipped, err
}

// clip cleans text from the target, and cuts it to 300 runes.
func clip(s string) string { return analyse.Clip(s) }

// hashMargin is the time that a Job keeps after the hash of the executable, so it can
// still upload and report.
const hashMargin = 30 * time.Second

// readBuildIDs reads the build ID of each mapped file. Tests replace it.
var readBuildIDs = analyse.ReadBuildIDs

// hashContext ends hashMargin before the Job deadline. A zero deadline gives no end.
func hashContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return ctx, func() {}
	}
	return context.WithDeadlineCause(ctx, deadline.Add(-hashMargin),
		fmt.Errorf("the Job deadline is less than %d s away", int(hashMargin.Seconds())))
}

// readBuild reads the build of the copy of the executable, after the debugger ended. The
// hash stops hashMargin before the Job deadline.
func readBuild(ctx context.Context, exe string, deadline time.Time) *analyse.Build {
	if exe == "" {
		return &analyse.Build{None: "no copy of the executable"}
	}
	ctx, cancel := hashContext(ctx, deadline)
	defer cancel()
	b := analyse.ReadBuild(ctx, exe, analyse.DefaultHashLimits)
	return &b
}

// readMapped lists the executable mappings of the maps text of the copy, as a crash does,
// with the build ID of each copy in root. It runs after the debugger, so the hash never
// adds to the pause. The hashes keep MappedHashTotal, and stop hashMargin before the Job
// deadline. A path that Clip changes gets no build ID, as at a crash.
func readMapped(ctx context.Context, proc fs.FS, pid int, maps []byte, build *analyse.Build, root string, skipped []Skip,
	deadline time.Time) ([]analyse.Mapped, *analyse.ExecMemory, int) {
	if maps == nil {
		return nil, nil, 0
	}
	files, mem := analyse.ExecMaps(string(maps))
	exe, _ := fs.ReadLink(proc, fmt.Sprintf("%d/exe", pid))
	exe = strings.TrimSuffix(exe, " (deleted)")
	why := map[string]string{}
	for _, s := range skipped {
		why[s.Path] = s.Reason
	}
	r, err := os.OpenRoot(root)
	if err == nil {
		defer r.Close()
	}
	var out []analyse.Mapped
	var rels []string
	more := 0
	for _, e := range files {
		if e.Memfd {
			continue
		}
		if len(out) == analyse.MaxMapped {
			more++
			continue
		}
		m, rel := analyse.Mapped{Path: analyse.Clip(e.Path), Exe: e.Path == exe}, ""
		switch {
		case m.Exe:
			m.ID, m.None = build.ID, build.None
		case m.Path != e.Path:
			m.None = "no build ID: the path has control characters, or is over 300 characters"
		case why[e.Path] != "":
			m.None = "not copied: " + analyse.Clip(why[e.Path])
		case err != nil:
			m.None = "no copy folder"
		default:
			var perr error
			if rel, perr = analyse.CopyPath(e.Path); perr != nil {
				m.None = "not copied: " + perr.Error()
			}
		}
		out, rels = append(out, m), append(rels, rel)
	}
	ctx, cancel := hashContext(ctx, deadline)
	defer cancel()
	for i, b := range readBuildIDs(ctx, r, rels, analyse.DefaultHashLimits, analyse.MappedHashTotal) {
		if rels[i] != "" {
			out[i].ID, out[i].None = b.ID, b.None
		}
	}
	return out, &mem, more
}

// mappedNote adds the note of a mapped list that stops at analyse.MaxMapped to the errors
// of m, as the crash side writes it, and returns it. It returns "" for a whole list.
func mappedNote(m *ResultMeta) string {
	if m.MappedMore == 0 {
		return ""
	}
	n := fmt.Sprintf("mapped: %d more files over the limit of %d are not listed", m.MappedMore, analyse.MaxMapped)
	m.Errors = append(m.Errors, n)
	return n
}

// ModuleOf names the file that maps addr in /proc/<pid>/maps, and the offset in that file.
func ModuleOf(maps []byte, addr uint64) (string, uint64, bool) {
	for line := range strings.Lines(string(maps)) {
		f := strings.Fields(line)
		if len(f) < 6 || !strings.HasPrefix(f[5], "/") {
			continue
		}
		lo, hi, _ := strings.Cut(f[0], "-")
		start, err1 := strconv.ParseUint(lo, 16, 64)
		end, err2 := strconv.ParseUint(hi, 16, 64)
		off, err3 := strconv.ParseUint(f[2], 16, 64)
		if err1 != nil || err2 != nil || err3 != nil || addr < start || addr >= end {
			continue
		}
		path := strings.Join(f[5:], " ")
		return path[strings.LastIndexByte(path, '/')+1:], addr - start + off, true
	}
	return "", 0, false
}

// settleFor is how long the Job watches the target after the debugger ended. dlv can
// leave a SIGSTOP that arrives after the end (issue #64).
var settleFor = time.Second

// settleExtraLooks is the number of looks after that window, after a resume.
// Each look sleeps 10 ms, so two looks add at most 20 ms.
const settleExtraLooks = 2

// pidEndedNote is the note for a changed start time. It names SIGCONT only after the
// Job sent that signal to the old process.
func pidEndedNote(pid int, resumed bool) string {
	if resumed {
		return fmt.Sprintf("The process %d ended after the Job sent SIGCONT to the old process, and the Job sent no further signal because the PID may name another process now", pid)
	}
	return fmt.Sprintf("The process %d ended, and the PID may name another process now, so the Job sent no signal", pid)
}

// settle watches the target for settleFor after the debugger ended, and returns a note,
// or "" if the target runs. A debugger that dies during the attach can leave a SIGSTOP
// behind, also more than one. So a target that ran before and goes to state T gets
// SIGCONT, each time. A target that its owner stopped stays stopped. After a resume, it
// looks again, at most settleExtraLooks times, also when the window is over. ptrace(2)
// calls the resume of a tracee buggy, so every note states what /proc shows.
func settle(proc fs.FS, pid int, before Proc, resume func(int) error) string {
	end, resumed := time.Now().Add(settleFor), false
	extra := 0
	for {
		p, err := ReadProc(proc, pid)
		if err != nil {
			return ""
		}
		if p.Start != before.Start {
			return pidEndedNote(pid, resumed)
		}
		if (p.State == "T" || p.State == "t") && before.State == "T" {
			return fmt.Sprintf("The process %d was stopped before the snapshot (state T), so the Job left it stopped", pid)
		}
		// A further stop after the bound stays stopped. The look after the loop does not resume.
		if time.Now().After(end) && extra >= settleExtraLooks {
			break
		}
		resumedNow := false
		if p.State == "T" {
			if resume(pid) != nil {
				break
			}
			resumed = true
			resumedNow = true
		}
		if time.Now().After(end) {
			if !resumedNow {
				break
			}
			extra++
		}
		time.Sleep(10 * time.Millisecond)
	}
	p, err := ReadProc(proc, pid)
	switch {
	case err != nil:
		return ""
	case p.Start != before.Start:
		return pidEndedNote(pid, resumed)
	case p.State != "T" && p.State != "t" && resumed:
		return fmt.Sprintf("The debugger left the process %d stopped, and the Job resumed it with SIGCONT", pid)
	case p.State != "T" && p.State != "t":
		return ""
	}
	return fmt.Sprintf("The process %d is still stopped (state %s): a person must resume it with kill -CONT %d", pid, p.State, pid)
}

// stderrMark separates the stdout of a debugger from its stderr in the output of
// RunDebugger. stderr comes last, so it never lands inside the lines of stdout.
const stderrMark = "\n--- corectx: stderr of the debugger ---\n"

// splitStderr returns the stdout and the stderr of an output of RunDebugger.
func splitStderr(out string) (string, string) {
	stdout, stderr, _ := strings.Cut(out, stderrMark)
	return stdout, stderr
}
