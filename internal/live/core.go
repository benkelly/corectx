package live

import (
	"context"
	"encoding/json"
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
		return "gdb", []string{"-batch", "-nx", "-iex", "set auto-load off",
			"-iex", "set sysroot " + root, "-iex", "set solib-search-path " + analyse.LibDirs(root),
			"-ex", "set pagination off", "-ex", "gcore " + core, exe, "-p", strconv.Itoa(pid)}, ""
	})
	if err != nil {
		return nil, "", err
	}
	st, err := os.Stat(core)
	if err != nil || st.Size() == 0 {
		stdout, stderr := splitStderr(d.out)
		msg := strings.TrimSpace(stderr + "\n" + stdout)
		return nil, "", fmt.Errorf("gdb wrote no core: %s", CleanName(msg[:min(len(msg), 300)]))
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
