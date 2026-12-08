package live

import (
	"context"
	"io/fs"
	"time"
)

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
	return nil, "", nil
}

// SnapshotPID takes the stacks of all threads of one process.
func SnapshotPID(proc fs.FS, pid int, reason string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	return nil, "", nil
}

// RunDebugger returns a Debugger that stops the debugger after maxPause.
func RunDebugger(maxPause time.Duration) Debugger {
	return func(ctx context.Context, name string, args []string, stdin string) (string, error) {
		return "", nil
	}
}

// CopyFiles copies the mapped files of pid into dir with CopyMapped, and returns the path
// of the executable for the debugger.
func CopyFiles(pid int, dir string) (string, []Skip, error) {
	return "", nil, nil
}
