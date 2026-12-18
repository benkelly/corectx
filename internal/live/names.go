package live

import (
	"fmt"
	"io/fs"

	"github.com/benkelly/corectx/internal/analyse"
)

// openProcText reads one cmdline or environ file. Tests replace it.
var openProcText = func(proc fs.FS, name string) ([]byte, bool, error) {
	f, err := proc.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return nil, false, nil
}

// ReadKindNames reads cmdline and environ of pid. The stub always reads, so a ping,
// profile, or stats call fails the test.
func ReadKindNames(kind string, on bool, proc fs.FS, pid int) (*analyse.ProcNames, error) {
	_, _, err := openProcText(proc, fmt.Sprintf("%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	_, _, err = openProcText(proc, fmt.Sprintf("%d/environ", pid))
	return nil, err
}
