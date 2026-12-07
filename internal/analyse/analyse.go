// Package analyse turns a core file into a short crash card.
package analyse

import (
	"bytes"
	"debug/buildinfo"
	"fmt"
	"os/exec"
	"strings"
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
}

// Run analyses core with the debugger that matches binary.
func Run(core, binary string) (*Crash, error) {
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
		cmd = exec.Command("gdb", "-batch", "-nx", "-ex", "set pagination off", "-ex", "set width 0",
			"-ex", "thread apply all bt", binary, core)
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
