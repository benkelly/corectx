package live

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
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
	VmSizeKB    int64 // VmSize. The core file length tracks this, not the bytes on disk
	SwapKB      int64 // VmSwap. Resident plus swap is the disk estimate
	Voluntary   int64 // context switches
	Involuntary int64
}

// clockTicks is USER_HZ, 100 on Linux for amd64 and arm64.
const clockTicks = 100

var containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// ContainerPIDs returns the processes whose cgroup names the container ID. It reads only
// /proc/<pid>/cgroup of the other processes.
func ContainerPIDs(proc fs.FS, id string) ([]int, error) {
	if !containerID.MatchString(id) {
		return nil, fmt.Errorf("bad container ID %q", id) // an empty ID would match every process
	}
	es, err := fs.ReadDir(proc, ".")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		b, err := fs.ReadFile(proc, e.Name()+"/cgroup")
		if err != nil {
			continue // the process ended
		}
		if strings.Contains(string(b), id) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids, nil
}

// ReadProc reads one process.
func ReadProc(proc fs.FS, pid int) (Proc, error) {
	b, err := fs.ReadFile(proc, fmt.Sprintf("%d/stat", pid))
	if err != nil {
		return Proc{}, err
	}
	s := string(b)
	// The comm can hold spaces and parentheses, so it ends at the last ")".
	open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || end < open {
		return Proc{}, fmt.Errorf("pid %d: bad stat", pid)
	}
	f := strings.Fields(s[end+1:])
	if len(f) < 20 {
		return Proc{}, fmt.Errorf("pid %d: short stat", pid)
	}
	num := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n }
	p := Proc{PID: pid, Comm: CleanName(s[open+1 : end]), State: f[0], PPID: int(num(1)), CPU: num(11) + num(12),
		Threads: int(num(17)), Start: num(19)}
	if b, err := fs.ReadFile(proc, fmt.Sprintf("%d/status", pid)); err == nil {
		for line := range strings.Lines(string(b)) {
			k, v, _ := strings.Cut(line, ":")
			n, _ := strconv.ParseInt(strings.Fields(v + " 0")[0], 10, 64)
			switch k {
			case "VmRSS":
				p.RSSKB = n
			case "VmSize":
				p.VmSizeKB = n
			case "VmSwap":
				p.SwapKB = n
			case "voluntary_ctxt_switches":
				p.Voluntary = n
			case "nonvoluntary_ctxt_switches":
				p.Involuntary = n
			}
		}
	}
	return p, nil
}

// CleanName replaces control and format characters with "?". A process sets its own name
// with prctl, so the name is text from the target, and it goes into cards for an agent.
func CleanName(s string) string { return analyse.CleanName(s) }

// maxListed is the number of processes that a card or an error names.
const maxListed = 20

func comms(procs []Proc) string {
	var names []string
	for _, p := range procs[:min(len(procs), maxListed)] {
		names = append(names, p.Comm)
	}
	if more := len(procs) - maxListed; more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(names, ", ")
}

func mostCPU(procs []Proc) Proc {
	return slices.MaxFunc(procs, func(a, b Proc) int {
		if a.CPU != b.CPU {
			return cmpUint(a.CPU, b.CPU)
		}
		return b.PID - a.PID // the lower PID wins a tie
	})
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// PickProcess chooses the process to inspect, and says why: the input, the only process,
// the only child of the oldest process (as under an init such as tini), or the process
// with the most CPU time.
func PickProcess(procs []Proc, want string) (Proc, string, error) {
	if len(procs) == 0 {
		return Proc{}, "", fmt.Errorf("no process in the container. The container may have restarted, or /proc may hide other processes (hidepid)")
	}
	if want != "" {
		match := slices.DeleteFunc(slices.Clone(procs), func(p Proc) bool { return p.Comm != want })
		if len(match) == 0 {
			return Proc{}, "", fmt.Errorf("no process %q in the container. Processes: %s", want, comms(procs))
		}
		return mostCPU(match), "the process input", nil
	}
	if len(procs) == 1 {
		return procs[0], "the only process", nil
	}
	oldest := slices.MinFunc(procs, func(a, b Proc) int {
		if a.Start != b.Start {
			return cmpUint(a.Start, b.Start)
		}
		return a.PID - b.PID
	})
	var children []Proc
	for _, p := range procs {
		if p.PPID == oldest.PID {
			children = append(children, p)
		}
	}
	if len(children) == 1 {
		return children[0], fmt.Sprintf("the only child of %s (pid %d), the oldest process", oldest.Comm, oldest.PID), nil
	}
	return mostCPU(procs), "the process with the most CPU time", nil
}

// PickContainer chooses the container of a pod, and returns its name and its ID: the
// input, else the annotation kubectl.kubernetes.io/default-container, else the only one.
func PickContainer(pod *corev1.Pod, want string) (string, string, error) {
	var names []string
	for _, c := range pod.Spec.Containers {
		names = append(names, c.Name)
	}
	name := want
	switch def := pod.Annotations["kubectl.kubernetes.io/default-container"]; {
	case want != "":
		if !slices.Contains(names, want) {
			return "", "", fmt.Errorf("no container %q in the pod. Containers: %s", want, strings.Join(names, ", "))
		}
	case def != "" && slices.Contains(names, def):
		name = def
	case len(names) == 1:
		name = names[0]
	default:
		return "", "", fmt.Errorf("the pod has %d containers: %s. Name one with container", len(names), strings.Join(names, ", "))
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name != name {
			continue
		}
		_, id, _ := strings.Cut(s.ContainerID, "://")
		if !containerID.MatchString(id) {
			break
		}
		return name, id, nil
	}
	return "", "", fmt.Errorf("container %s is not running", name)
}

// StatsOptions control one stats run. Sleep waits between two samples.
type StatsOptions struct {
	Seconds int
	Full    bool
	Sleep   func(time.Duration)
	// With Full, Copy copies the executable into Dir for its build, as for stacks.
	Copy     func(pid int, dir string) (exe string, maps []byte, skipped []Skip, err error)
	Dir      string
	Deadline time.Time
}

// StatsNoExe is the build reason of a stats result without full, which reads no executable.
const StatsNoExe = "stats reads no executable"

type sample struct {
	Second      int    `json:"second"`
	CPU         uint64 `json:"cpuTicks"`
	RSSKB       int64  `json:"rssKB"`
	Threads     int    `json:"threads"`
	State       string `json:"state"`
	Voluntary   int64  `json:"voluntary"`
	Involuntary int64  `json:"involuntary"`
	Files       *int   `json:"files,omitempty"` // with full: the count of names in fd
}

func mib(kb int64) string { return fmt.Sprintf("%.1f MiB", float64(kb)/1024) }

// Stats samples the chosen process of a container once each second, and returns the
// files of the result and a one-line summary. It reads the stat and status files of the
// processes in the container only, and never cmdline or environ.
func Stats(proc fs.FS, containerID, process string, o StatsOptions, m ResultMeta) (map[string][]byte, string, error) {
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
	files := func() *int {
		if !o.Full {
			return nil
		}
		if n, _, err := analyse.CountFDs(proc, fmt.Sprintf("%d/fd", chosen.PID)); err == nil {
			return &n
		}
		return nil
	}
	samples := []sample{{0, chosen.CPU, chosen.RSSKB, chosen.Threads, chosen.State, chosen.Voluntary, chosen.Involuntary, files()}}
	ended := ""
	for s := 1; s <= o.Seconds; s++ {
		o.Sleep(time.Second)
		p, err := ReadProc(proc, chosen.PID)
		if err != nil || p.Start != chosen.Start {
			ended = fmt.Sprintf("The process ended after %d s.\n", s-1)
			break
		}
		samples = append(samples, sample{s, p.CPU, p.RSSKB, p.Threads, p.State, p.Voluntary, p.Involuntary, files()})
	}
	first, last := samples[0], samples[len(samples)-1]
	var maxCPU float64
	maxRSS := first.RSSKB
	states := map[string]int{}
	for i, s := range samples {
		states[s.State]++
		maxRSS = max(maxRSS, s.RSSKB)
		if i > 0 {
			// One sample each second, so the ticks of one interval give the percent.
			// NOTE: planned second, not measured time. Pass a clock to Stats if the error matters.
			maxCPU = max(maxCPU, float64(s.CPU-samples[i-1].CPU)*100/clockTicks)
		}
	}
	avgCPU := 0.0
	if n := len(samples) - 1; n > 0 {
		avgCPU = float64(last.CPU-first.CPU) * 100 / clockTicks / float64(n)
	}
	var stateList []string
	for _, k := range slices.Sorted(maps.Keys(states)) {
		stateList = append(stateList, fmt.Sprintf("%s×%d", k, states[k]))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "STATS  %s (pid %d) in %s/%s\n", chosen.Comm, chosen.PID, m.Namespace, m.Pod)
	fmt.Fprintf(&b, "WHEN   %s, %d s, one sample each second\n", m.Time, len(samples)-1)
	fmt.Fprintf(&b, "WHY    %s\n", reason)
	b.WriteString(ended)
	b.WriteString("PROCESSES\n")
	// At most maxListed lines, and the chosen process is always one of them.
	listed := procs[:min(len(procs), maxListed)]
	if !slices.ContainsFunc(listed, func(p Proc) bool { return p.PID == chosen.PID }) {
		listed = append(slices.Clone(listed[:maxListed-1]), chosen)
	}
	for _, p := range listed {
		mark := ""
		if p.PID == chosen.PID {
			mark = "  (chosen)"
		}
		fmt.Fprintf(&b, "  pid %d  %s  %s%s\n", p.PID, p.Comm, p.State, mark)
	}
	if more := len(procs) - len(listed); more > 0 {
		fmt.Fprintf(&b, "  and %d more\n", more)
	}
	fmt.Fprintf(&b, "CPU      avg %.1f%%, max %.1f%%\n", avgCPU, maxCPU)
	fmt.Fprintf(&b, "MEMORY   rss start %s, end %s, max %s\n", mib(first.RSSKB), mib(last.RSSKB), mib(maxRSS))
	fmt.Fprintf(&b, "THREADS  %d\n", last.Threads)
	fmt.Fprintf(&b, "STATES   %s\n", strings.Join(stateList, " "))
	fmt.Fprintf(&b, "SWITCHES voluntary +%d, involuntary +%d\n", last.Voluntary-first.Voluntary, last.Involuntary-first.Involuntary)
	if o.Full {
		if n := last.Files; n != nil {
			fmt.Fprintf(&b, "FILES    %d open\n", *n)
		}
		if io, err := fs.ReadFile(proc, fmt.Sprintf("%d/io", chosen.PID)); err == nil {
			var read, write int64
			for line := range strings.Lines(string(io)) {
				k, v, _ := strings.Cut(line, ":")
				n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				switch k {
				case "read_bytes":
					read = n
				case "write_bytes":
					write = n
				}
			}
			fmt.Fprintf(&b, "IO       read %s, write %s since the process started\n", mib(read/1024), mib(write/1024))
		}
	}

	summary := fmt.Sprintf("%s (pid %d): CPU avg %.1f%%, max %.1f%%, rss %s", chosen.Comm, chosen.PID, avgCPU, maxCPU, mib(last.RSSKB))
	m.Summary = summary
	m.Build = &analyse.Build{None: StatsNoExe}
	if o.Full && o.Copy != nil {
		m.Build = statsBuild(chosen.PID, proc, o)
	}
	meta, _ := json.Marshal(m)
	stats, _ := json.Marshal(struct {
		PID     int      `json:"pid"`
		Comm    string   `json:"comm"`
		Reason  string   `json:"reason"`
		Samples []sample `json:"samples"`
	}{chosen.PID, chosen.Comm, reason, samples})
	return map[string][]byte{"card.md": []byte(b.String()), "meta.json": meta, "stats.json": stats}, summary, nil
}

// statsBuild copies the executable with o.Copy, and reads its build. The copy and the
// hash stop hashMargin before the Job deadline, so the Job can still upload its samples.
func statsBuild(pid int, proc fs.FS, o StatsOptions) *analyse.Build {
	ctx := context.Background()
	if !o.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, o.Deadline.Add(-hashMargin))
		defer cancel()
	}
	type copied struct {
		skipped []Skip
		err     error
	}
	done := make(chan copied, 1)
	go func() {
		_, _, skipped, err := o.Copy(pid, o.Dir)
		done <- copied{skipped, err}
	}()
	var c copied
	select {
	case <-ctx.Done():
		// The copy goroutine ends with the Job.
		return &analyse.Build{None: "the copy of the executable ran over the time limit"}
	case c = <-done:
	}
	exe := copiedExe(proc, pid, o.Dir)
	switch {
	case c.err != nil:
		return &analyse.Build{None: "no copy of the executable: " + clip(c.err.Error())}
	case exe == "" && len(c.skipped) > 0:
		return &analyse.Build{None: "no copy of the executable: " + clip(c.skipped[0].Reason)}
	}
	return readBuild(ctx, exe, o.Deadline)
}
