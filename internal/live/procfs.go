package live

import (
	"io/fs"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Proc is one process, from /proc/<pid>/stat and /proc/<pid>/status.
type Proc struct {
	PID, PPID   int
	Comm        string
	State       string
	Start       uint64 // start time in clock ticks after boot
	CPU         uint64 // user and system time in clock ticks
	Threads     int
	RSSKB       int64
	Voluntary   int64 // context switches
	Involuntary int64
}

// ContainerPIDs returns the processes whose cgroup names the container ID.
func ContainerPIDs(proc fs.FS, containerID string) ([]int, error) {
	return nil, nil
}

// ReadProc reads one process.
func ReadProc(proc fs.FS, pid int) (Proc, error) {
	return Proc{}, nil
}

// PickProcess chooses the process to inspect, and says why.
func PickProcess(procs []Proc, want string) (Proc, string, error) {
	return Proc{}, "", nil
}

// PickContainer chooses the container of a pod, and returns its name and its ID.
func PickContainer(pod *corev1.Pod, want string) (string, string, error) {
	return "", "", nil
}

// StatsOptions control one stats run. Sleep waits between two samples.
type StatsOptions struct {
	Seconds int
	Full    bool
	Sleep   func(time.Duration)
}

// Stats samples the chosen process of a container once each second, and returns the
// files of the result and a one-line summary.
func Stats(proc fs.FS, containerID, process string, o StatsOptions, m ResultMeta) (map[string][]byte, string, error) {
	return nil, "", nil
}
