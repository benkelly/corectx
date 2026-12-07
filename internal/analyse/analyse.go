// Package analyse turns a core file into a short crash card.
package analyse

import (
	"bytes"
	"debug/buildinfo"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Frame struct {
	Func string
	File string
	Line int
}

type Thread struct {
	ID       string
	State    string // Go wait reason, such as "chan receive"
	Crashing bool
	Frames   []Frame // innermost first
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
}

// Run analyses core with the debugger that matches binary. If sysroot is set, gdb loads
// shared libraries from it instead of from this machine.
func Run(core, binary, sysroot string) (*Crash, error) {
	sig, comm, err := readCore(core)
	if err != nil {
		return nil, err
	}
	c := &Crash{Runtime: "c", Process: comm, Signal: signalName(sig)}
	if _, err := buildinfo.ReadFile(binary); err == nil {
		c.Runtime = "go"
	}

	var cmd *exec.Cmd
	if c.Runtime == "go" {
		cmd = exec.Command("dlv", "core", binary, core, "--allow-non-terminal-interactive=true")
		cmd.Stdin = strings.NewReader("goroutines -t 50\nexit\n")
	} else {
		// auto-load off: never run scripts or libthread_db from the crashed program's files.
		args := []string{"-batch", "-nx", "-iex", "set auto-load off"}
		if sysroot != "" {
			args = append(args, "-iex", "set sysroot "+sysroot, "-iex", "set solib-search-path "+libDirs(sysroot))
		}
		args = append(args, "-ex", "set pagination off", "-ex", "set width 0", "-ex", "thread apply all bt", binary, core)
		cmd = exec.Command("gdb", args...)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w\n%s", cmd.Args[0], err, out.String())
	}

	if c.Runtime == "go" {
		c.Threads = parseDLV(out.String())
	} else {
		c.Threads = parseGDB(out.String())
	}
	if len(c.Threads) == 0 {
		return nil, fmt.Errorf("%s returned no stacks:\n%s", cmd.Args[0], out.String())
	}
	return c, nil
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
