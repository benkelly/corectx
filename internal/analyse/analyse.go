// Package analyse turns a core file into a short crash card.
package analyse

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type Frame struct {
	Index int // frame number in the debugger
	Func  string
	File  string
	Line  int
	Addr  uint64 `json:",omitempty"` // the program counter, for a frame with no symbol
}

type Thread struct {
	ID       string
	State    string // Go wait reason, such as "chan receive"
	Crashing bool
	Frames   []Frame // innermost first

	LWP       int `json:",omitempty"` // the kernel thread ID, for C
	LockOwner int `json:",omitempty"` // the LWP that owns the mutex this thread waits for, or -1 if not read
}

type Crash struct {
	Runtime string // "c" or "go"
	Process string
	Signal  string
	Threads []Thread

	// Optional capture context, shown on the card when set.
	Time  time.Time
	Node  string
	Pod   string
	Image string
	Build *Build `json:",omitempty"`
}

// Run analyses core with the debugger that matches binary. If sysroot is set, gdb loads
// shared libraries from it instead of from this machine.
func Run(core, binary, sysroot string) (*Crash, error) {
	sig, comm, err := readCore(core)
	if err != nil {
		return nil, err
	}
	c := &Crash{Runtime: "c", Process: comm, Signal: signalName(sig)}
	cmds, parse := crashCommands(), parseGDB
	if isGo(binary) {
		c.Runtime, cmds, parse = "go", []string{"goroutines -t 50"}, parseDLV
	}
	out, err := debug(context.Background(), c.Runtime == "go", core, binary, sysroot, cmds...)
	if err != nil {
		return nil, err
	}
	if c.Threads = parse(out); len(c.Threads) == 0 {
		return nil, fmt.Errorf("the debugger returned no stacks:\n%s", out)
	}
	return c, nil
}

var digits = regexp.MustCompile(`^[0-9]+$`)

// FrameVars returns the "args" or the "locals" of one frame. thread is the gdb thread
// number, or the goroutine ID for Go. The values are raw: callers must redact them.
func FrameVars(ctx context.Context, core, binary, sysroot, thread string, frame int, what string) (string, error) {
	if !digits.MatchString(thread) || frame < 0 || (what != "args" && what != "locals") {
		return "", fmt.Errorf("bad request: thread %q, frame %d, %q", thread, frame, what)
	}
	if isGo(binary) {
		out, err := debug(ctx, true, core, binary, sysroot, fmt.Sprintf("goroutine %s frame %d %s", thread, frame, what))
		if err != nil {
			return "", err
		}
		var lines []string
		for _, l := range strings.Split(ansi.ReplaceAllString(out, ""), "\n") {
			l = strings.TrimPrefix(l, "(dlv) ")
			if l != "" && l != "(dlv)" && !strings.HasPrefix(l, "Type 'help'") && !strings.Contains(l, "history file") {
				lines = append(lines, l)
			}
		}
		return strings.Join(lines, "\n"), nil
	}
	const marker = "--- corectx ---"
	out, err := debug(ctx, false, core, binary, sysroot,
		"thread "+thread, fmt.Sprintf("frame %d", frame), `echo `+marker+`\n`, "info "+what)
	if err != nil {
		return "", err
	}
	_, after, ok := strings.Cut(out, marker+"\n")
	if !ok {
		return "", fmt.Errorf("gdb: %s", strings.TrimSpace(out))
	}
	return strings.TrimSpace(after), nil
}

func isGo(binary string) bool {
	_, err := buildinfo.ReadFile(binary)
	return err == nil
}

// debug runs debugger commands on a core in batch mode and returns the combined output.
func debug(ctx context.Context, goRuntime bool, core, binary, sysroot string, cmds ...string) (string, error) {
	tool := "gdb"
	if goRuntime {
		tool = "dlv"
	}
	if _, err := exec.LookPath(tool); err != nil {
		return "", fmt.Errorf("%s is not on PATH: install %s, or run the corectx image, to read stacks and frame values", tool, tool)
	}
	var cmd *exec.Cmd
	if goRuntime {
		cmd = exec.CommandContext(ctx, "dlv", "core", binary, core, "--allow-non-terminal-interactive=true")
		cmd.Stdin = strings.NewReader(strings.Join(cmds, "\n") + "\nexit\n")
	} else {
		cmd = exec.CommandContext(ctx, "gdb", gdbArgs(core, binary, sysroot, cmds...)...)
	}
	// dlv replaces the first match of its working directory in every source path with ".".
	cmd.Dir = filepath.Dir(core)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w\n%s", cmd.Args[0], err, out.String())
	}
	return out.String(), nil
}

// libDirs lists every folder under sysroot. The loader can name a library by a path that
// differs from the copied one (/lib is often a symlink to /usr/lib), so gdb also searches
// these folders by file name.
func libDirs(sysroot string) string {
	var dirs []string
	filepath.WalkDir(sysroot, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	return strings.Join(dirs, ":")
}

// gdbArgs returns the arguments of a gdb run on a core.
// auto-load off: never run scripts or libthread_db from the crashed program's files.
// frame-arguments none, before the core loads: no frame line holds a value. info args
// still shows them, and the MCP server redacts that.
func gdbArgs(core, binary, sysroot string, cmds ...string) []string {
	args := []string{"-batch", "-nx", "-iex", "set auto-load off", "-iex", "set print frame-arguments none"}
	if sysroot != "" {
		args = append(args, "-iex", "set sysroot "+sysroot, "-iex", "set solib-search-path "+libDirs(sysroot))
	}
	args = append(args, "-ex", "set pagination off", "-ex", "set width 0")
	for _, c := range cmds {
		args = append(args, "-ex", c)
	}
	return append(args, binary, core)
}
