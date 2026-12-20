package live

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"golang.org/x/sys/unix"
)

// Core picks the process of a container, and writes its core to <o.Dir>/core.
func Core(ctx context.Context, proc fs.FS, containerID, process string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	chosen, reason, err := pickIn(proc, containerID, process)
	if err != nil {
		return nil, "", err
	}
	return CorePID(ctx, proc, chosen.PID, chosen.Start, reason, o, m)
}

// CorePID writes a core of one process with gdb gcore, for C and for Go, with the guards
// of a stack snapshot. The core goes to <o.Dir>/core, and the mapped files to
// <o.Dir>/root, as in a crash. The core stays on disk, for an upload in parts. With no
// o.Run, gdb runs with RunDebugger at CoreDumpLimit of the pause estimate.
func CorePID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
	attachNames(proc, pid, o.Names, &m)
	if err := coreLimits(proc, pid, o); err != nil {
		return nil, "", err
	}
	if err := corePause(proc, pid, o); err != nil {
		return nil, "", err
	}
	if o.Run == nil {
		o.Run = RunDebugger(coreRunLimit(proc, pid, o))
	}
	core, root := filepath.Join(o.Dir, "core"), filepath.Join(o.Dir, "root")
	d, err := debugTarget(ctx, proc, pid, start, o, root, func(exe string) (string, []string, string) {
		return "gdb", []string{"-batch", "-nx", "-iex", "set auto-load off", "-iex", "set print frame-arguments none",
			"-iex", "set sysroot " + root, "-iex", "set solib-search-path " + analyse.LibDirs(root),
			"-ex", "set pagination off", "-ex", "gcore " + core, exe, "-p", strconv.Itoa(pid)}, ""
	})
	if err != nil {
		return nil, "", dropCore(core, err)
	}
	st, err := os.Stat(core)
	if err != nil || st.Size() == 0 {
		stdout, stderr := splitStderr(d.out)
		msg := strings.TrimSpace(stderr + "\n" + stdout)
		return nil, "", dropCore(core, fmt.Errorf("gdb wrote no core: %s", CleanName(msg[:min(len(msg), 300)])))
	}
	if err := coreWhole(core, d.out); err != nil {
		return nil, "", dropCore(core, err)
	}
	linkBinary(proc, pid, root, filepath.Join(o.Dir, "binary"))
	m.Build = readBuild(ctx, copiedExe(proc, pid, root), o.Deadline)
	m.Mapped, m.ExecMemory, m.MappedMore = readMapped(ctx, proc, pid, d.maps, m.Build, root, d.skipped, o.Deadline)
	size := fmt.Sprintf("%.1f MiB", float64(st.Size())/(1<<20))
	var b strings.Builder
	b.WriteString("# corectx core card\n\n```text\n")
	fmt.Fprintf(&b, "CORE     core of %s (pid %d)\n", d.before.Comm, pid)
	if when, err := time.Parse(time.RFC3339, m.Time); err == nil {
		fmt.Fprintf(&b, "WHEN     %s\n", when.UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	if m.Pod != "" {
		fmt.Fprintf(&b, "POD      %s/%s\n", m.Namespace, m.Pod)
	}
	if m.Node != "" {
		fmt.Fprintf(&b, "NODE     %s\n", m.Node)
	}
	fmt.Fprintf(&b, "BUILD    %s\n", m.Build.Line())
	fmt.Fprintf(&b, "PAUSE    %d ms\nSIZE     %s\nWHY      %s\n", d.pause.Milliseconds(), size, reason)
	if d.note != "" {
		label := "STATE    "
		if strings.Contains(d.note, "resumed") {
			label = "RESUMED  "
		}
		b.WriteString(label + d.note + "\n")
	}
	for i, s := range d.skipped {
		if i == maxListed {
			fmt.Fprintf(&b, "SKIPPED  and %d more files\n", len(d.skipped)-maxListed)
			break
		}
		fmt.Fprintf(&b, "SKIPPED  %s: %s\n", CleanName(s.Path), CleanName(s.Reason))
	}
	if n := mappedNote(&m); n != "" {
		b.WriteString("LIMIT    " + n + "\n")
	}
	b.WriteString("```\n")
	m.Summary = fmt.Sprintf("core of %s (pid %d): %s, pause %d ms", d.before.Comm, pid, size, d.pause.Milliseconds())
	m.CoreFormat, m.CoreLength = CoreFormat, st.Size() // UploadCore sends this format
	meta, _ := json.Marshal(m)
	return map[string][]byte{"card.md": []byte(b.String()), "meta.json": meta}, m.Summary, nil
}

// coreWhole rejects a core that gdb could not finish. A full disk still leaves a file,
// and gdb can print Saved corefile. Each program segment must end inside the file.
func coreWhole(path, gdbOut string) error {
	for _, line := range strings.Split(gdbOut, "\n") {
		if strings.Contains(line, "No space left on device") || strings.Contains(line, "warning: writing") || strings.Contains(line, "warning: cannot close") {
			return fmt.Errorf("gdb could not write the whole core: %s", CleanName(strings.TrimSpace(line)))
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	ef, err := elf.NewFile(f)
	if err != nil {
		return fmt.Errorf("the core is cut: %w", err)
	}
	for _, prog := range ef.Progs {
		end := prog.Off + prog.Filesz
		if end < prog.Off || end > uint64(st.Size()) {
			return fmt.Errorf("the core is cut: a segment ends at %d, past the file of %d bytes", end, st.Size())
		}
	}
	return nil
}

// coreLimits refuses a dump that cannot fit. Both checks use the resident size plus swap,
// the data of the core. The upload, the bucket, and the MCP cache hold only that data
// (issue #91), so the file length, VmSize, has no limit here.
func coreLimits(proc fs.FS, pid int, o SnapshotOptions) error {
	if o.MaxCore <= 0 {
		return nil
	}
	p, err := ReadProc(proc, pid)
	disk := int64(0)
	if err == nil {
		disk = (p.RSSKB + p.SwapKB) << 10
	}
	if disk <= 0 {
		return fmt.Errorf("cannot read the memory size of pid %d", pid)
	}
	if disk > o.MaxCore {
		return fmt.Errorf("resident size plus swap %d bytes is over live.maxCoreSize of %d bytes", disk, o.MaxCore)
	}
	freeFn := o.Free
	if freeFn == nil {
		freeFn = freeSpace
	}
	free, err := freeFn(o.Dir)
	if err != nil {
		return fmt.Errorf("cannot read the free space of %s: %w", o.Dir, err)
	}
	if free < 2*disk {
		return fmt.Errorf("free space %d bytes is less than %d bytes, twice the resident size of %d bytes", free, 2*disk, disk)
	}
	return nil
}

// freeSpace returns the free bytes of dir. statfs of the Job folder /tmp shows the free
// space of the node disk under the emptyDir.
func freeSpace(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// corePause refuses a dump when gdb could hold the target past the liveness budget: when
// CoreDumpLimit of the estimate is over it. The estimate uses the resident size plus swap.
// The controller has no hostPID, so the Job applies this before gdb starts.
func corePause(proc fs.FS, pid int, o SnapshotOptions) error {
	if o.DumpRate <= 0 || o.Budget <= 0 {
		return nil
	}
	p, err := ReadProc(proc, pid)
	disk := int64(0)
	if err == nil {
		disk = (p.RSSKB + p.SwapKB) << 10
	}
	if err != nil || disk <= 0 {
		return fmt.Errorf("cannot read the resident size of pid %d", pid)
	}
	// One formula for the refusal and the kill: gdb can hold the target until CoreDumpLimit.
	est := dumpEstimate(disk, o.DumpRate)
	if limit := CoreDumpLimit(est); limit > o.Budget {
		return fmt.Errorf("a dump of %d bytes at live.dumpRate of %d bytes/s takes %s, and gdb can hold the target for up to %s, twice that plus %s, over the liveness budget of %s",
			disk, o.DumpRate, est, limit, gdbOverhead, o.Budget)
	}
	return nil
}

// coreDeadlineSeconds is the core Job deadline. gdb stops coreDumpMargin before it, so the
// Job can still delete the core and report. gdbOverhead covers the start and the detach
// of gdb, measured at 70 to 170 ms.
const (
	coreDeadlineSeconds = 300
	coreDumpMargin      = 30 * time.Second
	gdbOverhead         = time.Second
)

// CoreDumpLimit is the time limit of gdb for one core: twice the estimate plus
// gdbOverhead, and never later than coreDumpMargin before the core Job deadline.
func CoreDumpLimit(est time.Duration) time.Duration {
	cap := time.Duration(coreDeadlineSeconds)*time.Second - coreDumpMargin
	if est <= 0 {
		return cap
	}
	return min(2*est+gdbOverhead, cap)
}

// coreRunLimit is CoreDumpLimit of the estimate for pid: its resident size plus swap at
// o.DumpRate. With no rate or no size, it is the cap.
func coreRunLimit(proc fs.FS, pid int, o SnapshotOptions) time.Duration {
	p, err := ReadProc(proc, pid)
	if err != nil {
		return CoreDumpLimit(0)
	}
	return CoreDumpLimit(dumpEstimate((p.RSSKB+p.SwapKB)<<10, o.DumpRate))
}

// linkBinary links dst to the copy of the executable of pid in root. With no copy, there
// is no binary.
func linkBinary(proc fs.FS, pid int, root, dst string) {
	if src := copiedExe(proc, pid, root); src != "" {
		os.Link(src, dst)
	}
}

// copiedExe returns the path of the copy of the executable of pid in root, the copy that
// the device and inode check passed, or "" if there is no copy.
func copiedExe(proc fs.FS, pid int, root string) string {
	target, err := fs.ReadLink(proc, fmt.Sprintf("%d/exe", pid))
	rel := strings.TrimPrefix(target, "/")
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	src := filepath.Join(root, rel)
	if st, err := os.Lstat(src); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return src
}

// CoreResult is the work of a core Job. It dumps the core into o.Dir, in the layout of a
// crash: core, binary, and root/. It analyses the core for crash.json, hands o.Dir to
// upload, and then deletes the three, also after a failed upload or dump. It returns
// card.md, meta.json, and crash.json when the analysis works.
func CoreResult(ctx context.Context, proc fs.FS, containerID, process string, o SnapshotOptions, m ResultMeta, upload func(dir string) error) (map[string][]byte, error) {
	chosen, reason, err := pickIn(proc, containerID, process)
	if err != nil {
		return nil, err
	}
	return coreResultPID(ctx, proc, chosen.PID, chosen.Start, reason, o, m, upload)
}

func coreResultPID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o SnapshotOptions, m ResultMeta, upload func(dir string) error) (files map[string][]byte, err error) {
	core, binary, root := filepath.Join(o.Dir, "core"), filepath.Join(o.Dir, "binary"), filepath.Join(o.Dir, "root")
	defer func() {
		// The three hold memory and files of the target.
		rmErr := errors.Join(dropCore(core, nil), os.RemoveAll(binary), os.RemoveAll(root))
		if rmErr != nil {
			files, err = nil, errors.Join(err, rmErr)
		}
	}()
	if files, _, err = CorePID(ctx, proc, pid, start, reason, o, m); err != nil {
		return nil, err
	}
	// As the node agent does: a core whose analysis fails still goes up, with no crash.json.
	if c, aerr := analyse.Run(core, binary, root); aerr == nil {
		if b, jerr := json.Marshal(c); jerr == nil {
			files["crash.json"] = b
		}
		var meta ResultMeta
		if json.Unmarshal(files["meta.json"], &meta) == nil {
			meta.ThreadRoles = c.ThreadRoles()
			if b, jerr := json.Marshal(meta); jerr == nil {
				files["meta.json"] = b
			}
		}
	}
	if err := upload(o.Dir); err != nil {
		return nil, err
	}
	return files, nil
}

// FinishCore deletes the core file after upload, also when upload fails.
func FinishCore(path string, upload func() error) error {
	return dropCore(path, upload())
}

// dropCore deletes the core file. A missing file is not an error. A file that remains
// is named, because it can hold memory of the target.
func dropCore(path string, err error) error {
	if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		if err != nil {
			return fmt.Errorf("%w, and the core file remains: %v", err, rmErr)
		}
		return fmt.Errorf("the core file remains: %w", rmErr)
	}
	return err
}
