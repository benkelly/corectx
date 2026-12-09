package live

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

// ErrTimeLimit is the error of a debugger that RunDebugger stopped at live.maxPause.
var ErrTimeLimit = errors.New("time limit")

// Debugger runs one debugger command with stdin, and returns its output.
type Debugger func(ctx context.Context, name string, args []string, stdin string) (string, error)

// SnapshotOptions control one stack snapshot.
type SnapshotOptions struct {
	MaxPause time.Duration
	Run      Debugger
	// Copy prepares the files of the process for the debugger in dir: it returns the path
	// of the executable, and the mapped files that it skipped.
	Copy func(pid int, dir string) (exe string, skipped []Skip, err error)
	Dir  string
}

// Snapshot picks the process of a container, and takes the stacks of all its threads.
func Snapshot(proc fs.FS, containerID, process string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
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
	return SnapshotPID(proc, chosen.PID, reason, o, m)
}

// SnapshotPID takes the stacks of all threads of one process. It reads the start time of
// the PID before and after, so a PID that names another process at the end fails. Every
// function name and path in the card is text from the target, so it is cleaned.
func SnapshotPID(proc fs.FS, pid int, reason string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	before, err := ReadProc(proc, pid)
	if err != nil {
		return nil, "", err
	}
	exe, skipped, err := o.Copy(pid, o.Dir)
	if err != nil {
		return nil, "", fmt.Errorf("copy of the mapped files: %w", err)
	}
	rt, name, args, stdin := "c", "gdb", []string{"-batch", "-nx", "-iex", "set auto-load off",
		"-iex", "set sysroot " + o.Dir, "-iex", "set solib-search-path " + analyse.LibDirs(o.Dir),
		"-ex", "set pagination off", "-ex", "set width 0", "-ex", "thread apply all bt", exe, "-p", strconv.Itoa(pid)}, ""
	if _, err := buildinfo.ReadFile(exe); err == nil {
		// exit asks "Would you like to kill the process? [Y/n]", and the default is yes, so
		// the answer n must follow. quit -c works only with an --accept-multiclient server.
		rt, name, args, stdin = "go", "dlv", []string{"attach", strconv.Itoa(pid), exe, "--allow-non-terminal-interactive=true"},
			"goroutines -t 50\nexit\nn\n"
	}
	start := time.Now()
	out, err := o.Run(context.Background(), name, args, stdin)
	pause := time.Since(start)
	if err != nil {
		return nil, "", err
	}
	if after, err := ReadProc(proc, pid); err != nil || after.Start != before.Start {
		return nil, "", fmt.Errorf("pid %d has another start time after the snapshot: the process ended, and the PID may name another process now", pid)
	}
	threads := analyse.ParseStacks(rt, out)
	if len(threads) == 0 {
		return nil, "", fmt.Errorf("%s returned no stacks: %s", name, CleanName(out[:min(len(out), 300)]))
	}
	for i := range threads {
		t := &threads[i]
		t.Crashing = false // a snapshot has no crashing thread
		t.ID, t.State = CleanName(t.ID), CleanName(t.State)
		for j := range t.Frames {
			t.Frames[j].Func, t.Frames[j].File = CleanName(t.Frames[j].Func), CleanName(t.Frames[j].File)
		}
	}
	when, _ := time.Parse(time.RFC3339, m.Time)
	c := &analyse.Crash{Runtime: rt, Process: before.Comm, Threads: threads, Time: when, Node: m.Node}
	if m.Pod != "" {
		c.Pod = m.Namespace + "/" + m.Pod
	}
	notes := []string{"WHY      " + reason}
	for i, s := range skipped {
		if i == maxListed {
			notes = append(notes, fmt.Sprintf("SKIPPED  and %d more files", len(skipped)-maxListed))
			break
		}
		notes = append(notes, fmt.Sprintf("SKIPPED  %s: %s", CleanName(s.Path), CleanName(s.Reason)))
	}
	card := c.SnapshotCard(pause, notes)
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
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.SysProcAttr = debuggerAttr()
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = time.Second
		// Pdeathsig follows the OS thread that starts the child, so this goroutine keeps it.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err = cmd.Run()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("the debugger did not finish within live.maxPause of %s, so the Job stopped it. The process runs on", maxPause)
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w: %s", name, err, CleanName(out.String()[:min(out.Len(), 300)]))
		}
		return out.String(), nil
	}
}

// CopyFiles copies the mapped files of pid into dir with CopyMapped, and returns the path
// of the executable for the debugger.
func CopyFiles(pid int, dir string) (string, []Skip, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	_, skipped, err := CopyMapped(fmt.Sprintf("/proc/%d/root", pid), ParseMaps(maps), dir, DefaultLimits)
	return fmt.Sprintf("/proc/%d/exe", pid), skipped, err
}
