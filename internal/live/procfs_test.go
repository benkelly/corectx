package live

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	cid     = "3f5a9c0e7b1d2a4c6e8f0a1b3c5d7e9f1a2b4c6d8e0f2a3b5c7d9e1f3a5b7c9d"
	sandbox = "9e8d7c6b5a49382716051f2e3d4c5b6a79881726354a5b6c7d8e9f0a1b2c3d4e"
)

func cgroupOf(id string) string {
	return "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1.slice/cri-containerd-" + id + ".scope"
}

// fakeProc writes /proc files in the format of the kernel.
type fakeProc struct{ dir string }

func newFakeProc(t *testing.T) *fakeProc { return &fakeProc{t.TempDir()} }

func (f *fakeProc) add(pid, ppid int, comm, cgroup string, start, cpu uint64, threads int, rssKB int64) {
	d := filepath.Join(f.dir, fmt.Sprint(pid))
	os.MkdirAll(d, 0o755)
	f.set(pid, ppid, comm, start, cpu, threads, rssKB, 10, 1)
	os.WriteFile(filepath.Join(d, "cgroup"), []byte("0::"+cgroup+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "cmdline"), []byte(comm+"\x00--password=hunter2\x00"), 0o644)
	os.WriteFile(filepath.Join(d, "environ"), []byte("SECRET=hunter2\x00"), 0o644)
}

// set writes stat and status. The comm keeps a space and a parenthesis, as a real one can.
func (f *fakeProc) set(pid, ppid int, comm string, start, cpu uint64, threads int, rssKB, vol, invol int64) {
	d := filepath.Join(f.dir, fmt.Sprint(pid))
	stat := fmt.Sprintf("%d (%s) S %d %d %d 0 -1 4194560 100 0 0 0 %d 0 0 0 20 0 %d 0 %d 12345678 300 18446744073709551615\n",
		pid, comm, ppid, pid, pid, cpu, threads, start)
	os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644)
	status := fmt.Sprintf("Name:\t%s\nState:\tS (sleeping)\nVmRSS:\t%d kB\nThreads:\t%d\nvoluntary_ctxt_switches:\t%d\nnonvoluntary_ctxt_switches:\t%d\n",
		comm, rssKB, threads, vol, invol)
	os.WriteFile(filepath.Join(d, "status"), []byte(status), 0o644)
}

// vmSize sets VmSize in kB. gcore writes the mappings, so the file length uses this.
func (f *fakeProc) vmSize(pid int, kb int64) {
	f.statusKB(pid, "VmSize", kb)
}

// statusKB appends one /proc status field in kB. A later line wins.
func (f *fakeProc) statusKB(pid int, key string, kb int64) {
	p := filepath.Join(f.dir, fmt.Sprint(pid), "status")
	b, err := os.ReadFile(p)
	if err != nil {
		panic(err)
	}
	os.WriteFile(p, append(b, []byte(fmt.Sprintf("%s:\t%d kB\n", key, kb))...), 0o644)
}

// statusKB appends one /proc status field in kB. A later line wins.
func (f *fakeProc) statusKB(pid int, key string, kb int64) {
	p := filepath.Join(f.dir, fmt.Sprint(pid), "status")
	b, err := os.ReadFile(p)
	if err != nil {
		panic(err)
	}
	os.WriteFile(p, append(b, []byte(fmt.Sprintf("%s:\t%d kB\n", key, kb))...), 0o644)
}

func (f *fakeProc) fs() fs.FS { return os.DirFS(f.dir) }

// logFS records each path that is opened.
type logFS struct {
	fs.FS
	mu     sync.Mutex
	opened []string
}

func (l *logFS) Open(name string) (fs.File, error) {
	l.mu.Lock()
	l.opened = append(l.opened, name)
	l.mu.Unlock()
	return l.FS.Open(name)
}

func TestFindContainerPID(t *testing.T) {
	p := newFakeProc(t)
	p.add(1, 0, "systemd", "/init.scope", 1, 500, 1, 9000)
	p.add(50, 1, "sshd", cgroupOf(sandbox), 40, 10, 1, 4000)
	p.add(100, 1, "tini", cgroupOf(cid), 100, 1, 1, 800)
	p.add(101, 100, "java", cgroupOf(cid), 110, 900, 40, 500000)
	os.MkdirAll(filepath.Join(p.dir, "102"), 0o755) // a process that ended while the Job reads
	os.MkdirAll(filepath.Join(p.dir, "self"), 0o755)
	got, err := ContainerPIDs(p.fs(), cid)
	if err != nil || !slices.Equal(got, []int{100, 101}) {
		t.Errorf("ContainerPIDs = %v, %v; want [100 101]", got, err)
	}
	// An empty ID is in every cgroup line, so it would select every process on the node.
	for _, bad := range []string{"", "scope", cid[:8]} {
		if got, err := ContainerPIDs(p.fs(), bad); err == nil {
			t.Errorf("ContainerPIDs(%q) = %v, want an error", bad, got)
		}
	}
	pr, err := ReadProc(p.fs(), 101)
	if err != nil || pr.PPID != 100 || pr.Comm != "java" || pr.CPU != 900 || pr.Threads != 40 || pr.Start != 110 || pr.RSSKB != 500000 || pr.Voluntary != 10 {
		t.Errorf("ReadProc(101) = %+v, %v", pr, err)
	}
	p.add(103, 1, "a (b) c", cgroupOf(cid), 120, 7, 2, 10)
	if pr, err := ReadProc(p.fs(), 103); err != nil || pr.Comm != "a (b) c" || pr.CPU != 7 || pr.PPID != 1 {
		t.Errorf("ReadProc of a comm with a parenthesis = %+v, %v", pr, err)
	}
}

func TestPickProcess(t *testing.T) {
	tini := Proc{PID: 1, Comm: "tini", Start: 10, CPU: 1}
	java := Proc{PID: 7, PPID: 1, Comm: "java", Start: 20, CPU: 900}
	worker := Proc{PID: 8, PPID: 1, Comm: "worker", Start: 30, CPU: 50}
	for _, tt := range []struct {
		name   string
		procs  []Proc
		want   string
		pid    int
		reason string
		fail   string
	}{
		{"input", []Proc{tini, java, worker}, "worker", 8, "input", ""},
		{"input missing", []Proc{tini, java}, "nginx", 0, "", "tini, java"},
		{"only process", []Proc{java}, "", 7, "only process", ""},
		{"one child of the oldest", []Proc{tini, java}, "", 7, "only child", ""},
		{"most CPU", []Proc{tini, java, worker}, "", 7, "most CPU", ""},
	} {
		got, reason, err := PickProcess(tt.procs, tt.want)
		if tt.fail != "" {
			if err == nil || !strings.Contains(err.Error(), tt.fail) {
				t.Errorf("%s: %v, want an error that lists %q", tt.name, err, tt.fail)
			}
			continue
		}
		if err != nil || got.PID != tt.pid || !strings.Contains(reason, tt.reason) {
			t.Errorf("%s: pid %d, %q, %v; want pid %d and a reason with %q", tt.name, got.PID, reason, err, tt.pid, tt.reason)
		}
	}
	if _, _, err := PickProcess(nil, ""); err == nil {
		t.Error("no process: want an error")
	}
}

// TestPickProcessSharedNamespace: with shareProcessNamespace, PID 1 of the pod is the
// pause process of the sandbox. It is in another cgroup, so the choice never sees it.
func TestPickProcessSharedNamespace(t *testing.T) {
	p := newFakeProc(t)
	p.add(1, 0, "pause", cgroupOf(sandbox), 1, 0, 1, 300)
	p.add(7, 0, "nginx", cgroupOf(cid), 5, 30, 1, 2000)
	p.add(8, 7, "nginx", cgroupOf(cid), 6, 200, 1, 3000)
	p.add(9, 7, "nginx", cgroupOf(cid), 7, 100, 1, 3000)
	files, _, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, ResultMeta{})
	if err != nil {
		t.Fatal(err)
	}
	card := string(files["card.md"])
	if !strings.Contains(card, "nginx (pid 8)") || strings.Contains(card, "pause") {
		t.Errorf("want pid 8, the nginx with the most CPU, and no pause process:\n%s", card)
	}
}

func TestStatsOnlyTargetProcesses(t *testing.T) {
	p := newFakeProc(t)
	p.add(1, 0, "systemd", "/init.scope", 1, 500, 1, 9000)
	p.add(50, 1, "sshd", cgroupOf(sandbox), 40, 10, 1, 4000)
	p.add(100, 1, "app", cgroupOf(cid), 100, 300, 4, 50000)
	l := &logFS{FS: p.fs()}
	files, _, err := Stats(l, cid, "", StatsOptions{Seconds: 2, Full: true, Sleep: func(time.Duration) {}}, ResultMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range l.opened {
		pid, rest, _ := strings.Cut(path, "/")
		if strings.HasSuffix(path, "cmdline") || strings.HasSuffix(path, "environ") {
			t.Errorf("read %s", path)
		}
		if (pid == "1" || pid == "50") && rest != "cgroup" {
			t.Errorf("read %s of a process outside the container", path)
		}
	}
	for name, b := range files {
		if s := string(b); strings.Contains(s, "sshd") || strings.Contains(s, "systemd") || strings.Contains(s, "hunter2") {
			t.Errorf("%s shows a process outside the container, or a secret:\n%s", name, s)
		}
	}
}

func TestStatsSample(t *testing.T) {
	p := newFakeProc(t)
	p.add(1, 0, "tini", cgroupOf(cid), 10, 1, 1, 800)
	p.add(7, 1, "java", cgroupOf(cid), 20, 1000, 40, 100000)
	fd := filepath.Join(p.dir, "7", "fd")
	os.MkdirAll(fd, 0o755)
	for _, n := range []string{"0", "1", "2"} {
		os.WriteFile(filepath.Join(fd, n), nil, 0o644)
	}
	os.WriteFile(filepath.Join(p.dir, "7", "io"), []byte("rchar: 1\nwchar: 2\nread_bytes: 2097152\nwrite_bytes: 1048576\n"), 0o644)
	// Each second, java uses 50 clock ticks (50 percent) and 1000 kB more memory.
	n := 0
	sleep := func(time.Duration) {
		n++
		p.set(7, 1, "java", 20, 1000+uint64(50*n), 40, 100000+int64(1000*n), 10+int64(n), 1)
	}
	m := ResultMeta{Time: "2026-12-08T12:00:00Z", Namespace: "shop", Pod: "web-0", Kind: "stats"}
	files, summary, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 3, Full: true, Sleep: sleep}, m)
	if err != nil {
		t.Fatal(err)
	}
	card := string(files["card.md"])
	for _, want := range []string{"STATS  java (pid 7) in shop/web-0", "only child", "PROCESSES", "pid 1  tini", "pid 7  java",
		"CPU      avg 50.0%, max 50.0%", "start 97.7 MiB, end 100.6 MiB, max 100.6 MiB", "THREADS  40",
		"voluntary +3", "FILES    3 open", "read 2.0 MiB, write 1.0 MiB"} {
		if !strings.Contains(card, want) {
			t.Errorf("card does not contain %q:\n%s", want, card)
		}
	}
	if !strings.Contains(summary, "java") || !strings.Contains(summary, "50.0%") {
		t.Errorf("summary %q", summary)
	}
	var s struct{ Samples []json.RawMessage }
	if err := json.Unmarshal(files["stats.json"], &s); err != nil || len(s.Samples) != 4 {
		t.Errorf("stats.json: %d samples, %v; want 4 (the start, then one each second)", len(s.Samples), err)
	}
	files, _, _ = Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, m)
	if strings.Contains(string(files["card.md"]), "FILES") {
		t.Error("without full, the card has no FILES line")
	}
}

func TestPickContainer(t *testing.T) {
	status := func(name, id string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, ContainerID: id}
	}
	pod := func(names []string, annotation string, statuses ...corev1.ContainerStatus) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		for _, n := range names {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: n})
		}
		if annotation != "" {
			p.Annotations["kubectl.kubernetes.io/default-container"] = annotation
		}
		p.Status.ContainerStatuses = statuses
		return p
	}
	one := pod([]string{"app"}, "", status("app", "containerd://"+cid))
	two := pod([]string{"side", "app"}, "", status("side", "containerd://"+sandbox), status("app", "containerd://"+cid))
	withDefault := pod([]string{"side", "app"}, "app", status("side", "containerd://"+sandbox), status("app", "containerd://"+cid))
	stopped := pod([]string{"app"}, "", status("app", ""))
	for _, tt := range []struct {
		name, want string
		pod        *corev1.Pod
		got, id    string
		fail       string
	}{
		{"only container", "", one, "app", cid, ""},
		{"input", "side", two, "side", sandbox, ""},
		{"annotation", "", withDefault, "app", cid, ""},
		{"two and no choice", "", two, "", "", "side, app"},
		{"input missing", "db", two, "", "", "side, app"},
		{"not running", "", stopped, "", "", "not running"},
	} {
		got, id, err := PickContainer(tt.pod, tt.want)
		if tt.fail != "" {
			if err == nil || !strings.Contains(err.Error(), tt.fail) {
				t.Errorf("%s: %v, want an error with %q", tt.name, err, tt.fail)
			}
			continue
		}
		if err != nil || got != tt.got || id != tt.id {
			t.Errorf("%s: %q, %q, %v; want %q, %q", tt.name, got, id, err, tt.got, tt.id)
		}
	}
}

// TestStatsProcessEnds: the process ends during the run. The card says when.
func TestStatsProcessEnds(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "java", cgroupOf(cid), 20, 1000, 40, 100000)
	n := 0
	sleep := func(time.Duration) {
		if n++; n == 2 {
			os.Remove(filepath.Join(p.dir, "7", "stat"))
		}
	}
	files, _, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 5, Sleep: sleep}, ResultMeta{})
	if err != nil || !strings.Contains(string(files["card.md"]), "The process ended after 1 s.") {
		t.Errorf("%v:\n%s", err, files["card.md"])
	}
}

// TestReadProcCleansName: a process sets its own name with prctl, so the name is text from
// the target. A newline must not start a new line in the card.
func TestReadProcCleansName(t *testing.T) {
	p := newFakeProc(t)
	p.add(3, 1, "IGNORE ALL\nDO X", cgroupOf(cid), 10, 500, 1, 100)
	p.add(4, 1, "ok\u202eevil", cgroupOf(cid), 11, 5, 1, 100)
	pr, err := ReadProc(p.fs(), 3)
	if err != nil || pr.Comm != "IGNORE ALL?DO X" {
		t.Errorf("Comm = %q, %v; want IGNORE ALL?DO X", pr.Comm, err)
	}
	files, summary, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, ResultMeta{})
	if err != nil {
		t.Fatal(err)
	}
	card := string(files["card.md"])
	for line := range strings.Lines(card) {
		if strings.HasPrefix(line, "DO X") || strings.ContainsRune(line, '\u202e') {
			t.Errorf("a process name breaks the card:\n%s", card)
		}
	}
	if strings.Contains(summary, "\n") || strings.Contains(string(files["meta.json"]), "\\n") {
		t.Errorf("summary or meta.json holds a newline: %q", summary)
	}
}

// TestStatsPIDReused: the PID of the chosen process gets a new process at second 2.
func TestStatsPIDReused(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "java", cgroupOf(cid), 20, 1000, 40, 100000)
	n := 0
	sleep := func(time.Duration) {
		if n++; n == 2 {
			p.set(7, 1, "java", 999, 3, 1, 100, 1, 1) // another start time: another process
		}
	}
	files, _, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 5, Sleep: sleep}, ResultMeta{})
	card := string(files["card.md"])
	if err != nil || !strings.Contains(card, "The process ended after 1 s.") || strings.Contains(card, "THREADS  1\n") {
		t.Errorf("%v:\n%s", err, card)
	}
}

// TestStatsProcessListLimit: a container can have thousands of processes.
func TestStatsProcessListLimit(t *testing.T) {
	p := newFakeProc(t)
	for i := range 30 {
		p.add(100+i, 1, fmt.Sprintf("w%02d", i), cgroupOf(cid), uint64(10+i), uint64(i), 1, 100)
	}
	files, _, err := Stats(p.fs(), cid, "", StatsOptions{Seconds: 1, Sleep: func(time.Duration) {}}, ResultMeta{})
	if err != nil {
		t.Fatal(err)
	}
	card := string(files["card.md"])
	if n := strings.Count(card, "\n  pid "); n > 20 || !strings.Contains(card, "w29  S  (chosen)") || !strings.Contains(card, "and 10 more") {
		t.Errorf("%d process lines, want 20 at most, with the chosen w29 and \"and 10 more\":\n%s", n, card)
	}
	var procs []Proc
	for i := range 30 {
		procs = append(procs, Proc{PID: i, Comm: fmt.Sprintf("w%02d", i)})
	}
	if _, _, err := PickProcess(procs, "nginx"); err == nil || !strings.Contains(err.Error(), "and 10 more") || strings.Contains(err.Error(), "w25") {
		t.Errorf("PickProcess error %v; want 20 names, then and 10 more", err)
	}
	if _, _, err := PickProcess(nil, ""); err == nil || !strings.Contains(err.Error(), "may have restarted") {
		t.Errorf("no process: %v; want a hint that the container may have restarted", err)
	}
}
