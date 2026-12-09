package live

import (
	"context"
	"io/fs"
)

// Perf is what perf script printed, folded: each stack from the root to the leaf, joined
// by ";", with its number of samples.
type Perf struct {
	Folded  map[string]int
	Self    map[string]int // samples of each leaf function
	Samples int
	Short   int // samples with 2 frames or fewer
	Unnamed int // samples whose leaf has no symbol
}

// ParsePerf reads the output of perf script for one process.
func ParsePerf(comm, out string) Perf {
	return Perf{}
}

// ProfileOptions control one CPU profile.
type ProfileOptions struct {
	Seconds int
	Run     Debugger // runs perf record, then perf script
	Copy    func(pid int, dir string) (exe string, skipped []Skip, err error)
	Dir     string
}

// Profile picks the process of a container, and samples it with perf.
func Profile(ctx context.Context, proc fs.FS, containerID, process string, o ProfileOptions, m ResultMeta) (map[string][]byte, string, error) {
	return nil, "", nil
}

// ProfilePID samples one process with perf, and builds the card and profile.folded.
func ProfilePID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o ProfileOptions, m ResultMeta) (map[string][]byte, string, error) {
	return nil, "", nil
}
