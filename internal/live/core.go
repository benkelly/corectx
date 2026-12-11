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
// <o.Dir>/root, as in a crash. The core stays on disk, for an upload in parts.
func CorePID(ctx context.Context, proc fs.FS, pid int, start uint64, reason string, o SnapshotOptions, m ResultMeta) (map[string][]byte, string, error) {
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
	b.WriteString("```\n")
	m.Summary = fmt.Sprintf("core of %s (pid %d): %s, pause %d ms", d.before.Comm, pid, size, d.pause.Milliseconds())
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
