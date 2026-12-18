package live

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/benkelly/corectx/internal/analyse"
)

// openProcText reads one cmdline or environ file. Tests replace it.
var openProcText = func(proc fs.FS, name string) ([]byte, bool, error) {
	f, err := proc.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return analyse.ReadProcText(f, analyse.MaxProcText)
}

// ReadKindNames reads cmdline and environ only for stacks and core, and only when on
// is true. ping, profile, and stats do not read them.
func ReadKindNames(kind string, on bool, proc fs.FS, pid int) (*analyse.ProcNames, error) {
	if !on || (kind != "stacks" && kind != "core") {
		return nil, nil
	}
	n, reason := readProcNames(proc, pid)
	if reason != "" && n == nil {
		return nil, fmt.Errorf("%s", reason)
	}
	return n, nil
}

// readProcNames reads the two files of one process. A failed read leaves that list out
// and returns the reason. It never returns the file text.
func readProcNames(proc fs.FS, pid int) (*analyse.ProcNames, string) {
	n := &analyse.ProcNames{}
	got := false
	var reasons, cuts []string
	id := fmt.Sprint(pid)
	cmd, cmdCut, err := openProcText(proc, id+"/cmdline")
	if err != nil {
		reasons = append(reasons, "cmdline: "+err.Error())
	} else {
		got = true
		args, pos, other := analyse.ArgNames(analyse.SplitNUL(cmd))
		args, more := capNameList(args)
		n.Args, n.ArgsOther, n.ArgsMore, n.Positional = args, other, more, pos
		if cmdCut {
			cuts = append(cuts, "cmdline")
		}
	}
	env, envCut, err := openProcText(proc, id+"/environ")
	if err != nil {
		reasons = append(reasons, "environ: "+err.Error())
	} else {
		got = true
		names, other := analyse.EnvNames(analyse.SplitNUL(env))
		names, more := capNameList(names)
		n.Env, n.EnvOther, n.EnvMore = names, other, more
		if envCut {
			cuts = append(cuts, "environ")
		}
	}
	if !got {
		return nil, strings.Join(reasons, "; ")
	}
	if len(cuts) > 0 {
		n.Cut = strings.Join(cuts, " and ") + fmt.Sprintf(" cut at %d KiB", analyse.MaxProcText>>10)
	}
	return n, strings.Join(reasons, "; ")
}

func capNameList(names []string) ([]string, int) {
	if names == nil {
		names = []string{}
	}
	if len(names) <= analyse.MaxNames {
		return names, 0
	}
	return names[:analyse.MaxNames], len(names) - analyse.MaxNames
}

// attachNames reads names into m when on is true. A failed read leaves names out of
// that kind, names the reason, and never stops the Job.
func attachNames(proc fs.FS, pid int, on bool, m *ResultMeta) {
	if !on {
		return
	}
	n, reason := readProcNames(proc, pid)
	m.Names = n
	if reason != "" {
		m.Errors = append(m.Errors, reason)
	}
}
