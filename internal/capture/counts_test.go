package capture

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// countsProc writes /proc/42 with a status file and an fd folder with n entries. An empty
// status writes no status file, and n < 0 writes no fd folder.
func countsProc(t *testing.T, status string, n int) string {
	t.Helper()
	proc := t.TempDir()
	d := filepath.Join(proc, "42")
	os.MkdirAll(d, 0o755)
	if status != "" {
		os.WriteFile(filepath.Join(d, "status"), []byte(status), 0o644)
	}
	if n >= 0 {
		os.MkdirAll(filepath.Join(d, "fd"), 0o755)
		for i := range n {
			os.WriteFile(filepath.Join(d, "fd", strings.Repeat("1", i+1)), nil, 0o644)
		}
	}
	return proc
}

func collectIn(t *testing.T, proc string) *Meta {
	t.Helper()
	base := t.TempDir()
	if err := Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "spool", "1796648520-42")
	if b, _ := os.ReadFile(filepath.Join(dir, "core")); string(b) != "CORE" {
		t.Errorf("core = %q, want the core", b)
	}
	m, err := readMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// val is the value of p, or nil.
func val[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func hasError(m *Meta, s string) bool { return strings.Contains(strings.Join(m.Errors, "\n"), s) }

// TestCollectCounts: BL5 criterion 1. meta.json of a crash has threads, rss_kb, and files.
// The helper reads at most 64 KiB of status. A failed read leaves the value out, names
// the reason, and never stops the capture.
func TestCollectCounts(t *testing.T) {
	status := "Name:\tapp\nState:\tS (sleeping)\nVmRSS:\t   61440 kB\nThreads:\t12\n"
	m := collectIn(t, countsProc(t, status, 3))
	if m.Threads == nil || *m.Threads != 12 || m.RSSKB == nil || *m.RSSKB != 61440 || m.Files == nil || *m.Files != 3 {
		t.Errorf("threads %v, rss_kb %v, files %v; want 12, 61440, and 3", val(m.Threads), val(m.RSSKB), val(m.Files))
	}
	if hasError(m, "status") || hasError(m, "fd") {
		t.Errorf("errors %q, want none for status or fd", m.Errors)
	}

	// Threads and VmRSS after 64 KiB: the helper never reads that far.
	long := "Name:\tapp\n" + strings.Repeat("Pad:\t0\n", 70<<10/7) + "VmRSS:\t61440 kB\nThreads:\t12\n"
	m = collectIn(t, countsProc(t, long, 3))
	if m.Threads != nil || m.RSSKB != nil || !hasError(m, "status") {
		t.Errorf("status over 64 KiB: threads %v, rss_kb %v, errors %q; want no values and a status error", val(m.Threads), val(m.RSSKB), m.Errors)
	}

	m = collectIn(t, countsProc(t, "", -1))
	if m.Threads != nil || m.RSSKB != nil || m.Files != nil || !hasError(m, "status") || !hasError(m, "fd") {
		t.Errorf("no status and no fd: threads %v, rss_kb %v, files %v, errors %q; want no values and both reasons",
			val(m.Threads), val(m.RSSKB), val(m.Files), m.Errors)
	}
}

// TestCollectFDCountNoFollow: BL5 criterion 6. The count of /proc/<pid>/fd lists the
// folder only. A link to a FIFO and a link to a missing file count, and neither opens.
func TestCollectFDCountNoFollow(t *testing.T) {
	proc := countsProc(t, "Threads:\t1\nVmRSS:\t4 kB\n", 0)
	fd := filepath.Join(proc, "42", "fd")
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(t.TempDir(), "file")
	os.WriteFile(reg, nil, 0o644)
	os.Symlink(fifo, filepath.Join(fd, "0"))
	os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(fd, "1"))
	os.Symlink(reg, filepath.Join(fd, "2"))

	// An open of the FIFO for reading waits for a writer, so a helper that opens it hangs.
	base := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- Collect(base, proc, 42, 11, 1796648520, strings.NewReader("CORE")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		m, err := readMeta(filepath.Join(base, "spool", "1796648520-42"))
		if err != nil {
			t.Fatal(err)
		}
		if m.Files == nil || *m.Files != 3 {
			t.Errorf("files %v, want 3: each name counts, also a link to a missing file", val(m.Files))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the helper hangs: it opened the FIFO behind fd/0")
	}
}
