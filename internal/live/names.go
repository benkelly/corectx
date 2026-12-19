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

// readProcNames reads the two files of one process. A failed read leaves that list out
// and returns the reason. It never returns the file text.
func readProcNames(proc fs.FS, pid int) (*analyse.ProcNames, string) {
	var reasons []string
	id := fmt.Sprint(pid)
	cmd, cmdCut, cmdErr := openProcText(proc, id+"/cmdline")
	env, envCut, envErr := openProcText(proc, id+"/environ")
	if cmdErr != nil {
		reasons = append(reasons, "cmdline: "+cmdErr.Error())
	}
	if envErr != nil {
		reasons = append(reasons, "environ: "+envErr.Error())
	}
	if cmdErr != nil && envErr != nil {
		return nil, strings.Join(reasons, "; ")
	}
	return analyse.NamesFrom(cmd, cmdErr == nil, cmdCut, env, envErr == nil, envCut), strings.Join(reasons, "; ")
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
