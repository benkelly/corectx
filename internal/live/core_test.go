package live

import (
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/testbin"
)

var coreMeta = ResultMeta{Time: "2026-12-08T12:00:00Z", Namespace: "demo", Pod: "spin", Kind: "core", Node: "n1"}

// coreOpts writes a core of size bytes where gdb is told to, as gcore does.
func coreOpts(t *testing.T, d *fakeDebugger, exe string, size int) SnapshotOptions {
	o := snapshotOpts(d, exe, nil)
	o.Dir = t.TempDir()
	o.Run = func(ctx context.Context, name string, args []string, stdin string) (string, error) {
		for _, a := range args {
			if path, ok := strings.CutPrefix(a, "gcore "); ok && size >= 0 {
				body := make([]byte, size)
				if size >= 120 {
					copy(body, elfCore(size-120, size-120))
				}
				os.WriteFile(path, body, 0o600)
			}
		}
		return d.run(ctx, name, args, stdin)
	}
	return o
}

// TestSnapshotCore: gdb writes the core with gcore, for C and for Go, with the same guards
// as a stack snapshot. The card shows the size and the dump time (L3 criterion 6).
func TestSnapshotCorePause(t *testing.T) {
	goExe, _ := testbin.Go(t)
	for _, exe := range []string{"/bin/sh", goExe} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		d := &fakeDebugger{}
		o := coreOpts(t, d, exe, 3<<20)
		copied := ""
		o.Copy = func(_ int, dir string) (string, []byte, []Skip, error) { copied = dir; return exe, nil, nil, nil }
		files, summary, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
		if err != nil {
			t.Fatalf("%s: %v", exe, err)
		}
		args := strings.Join(d.args, " ")
		i := slices.Index(d.args, "set print frame-arguments none")
		bin := slices.Index(d.args, exe)
		if d.name != "gdb" || !strings.Contains(args, "-iex set auto-load off") || !strings.Contains(args, "-batch") ||
			i < 1 || d.args[i-1] != "-iex" || bin < 0 || i > bin ||
			!slices.Contains(d.args, "gcore "+filepath.Join(o.Dir, "core")) || !strings.HasSuffix(args, "-p 7") {
			t.Errorf("%s: %s %s; want -iex set print frame-arguments none before the binary", exe, d.name, args)
		}
		// The layout of a crash: the core in the folder, the mapped files in root.
		if root := filepath.Join(o.Dir, "root"); copied != root || !slices.Contains(d.args, "set sysroot "+root) {
			t.Errorf("%s: copy to %q, args %s; want the files and the sysroot in %s", exe, copied, args, root)
		}
		card := string(files["card.md"])
		for _, want := range []string{"CORE     core of spin (pid 7)", "POD      demo/spin", "PAUSE    ", "SIZE     3.0 MiB", "WHY      the only process"} {
			if !strings.Contains(card, want) {
				t.Errorf("%s: card has no %q:\n%s", exe, want, card)
			}
		}
		var m ResultMeta
		if json.Unmarshal(files["meta.json"], &m); m.Kind != "core" || m.Summary != summary || !strings.Contains(summary, "3.0 MiB") {
			t.Errorf("%s: meta %+v, summary %q", exe, m, summary)
		}
		if _, ok := files["core"]; ok {
			t.Errorf("%s: the core is in the files map; it stays in o.Dir for a streamed upload", exe)
		}
	}
}

// TestSnapshotCoreTimeout: at the time limit, RunDebugger stops gdb, and the error says
// what the target does now (L3 criterion 7, with the live test).
func TestSnapshotCoreTimeout(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	o := coreOpts(t, &fakeDebugger{}, "/bin/sh", -1)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		os.WriteFile(filepath.Join(o.Dir, "core"), []byte("partial"), 0o600)
		return "", fmt.Errorf("gdb: %w", ErrTimeLimit)
	}
	files, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	if err == nil || !strings.Contains(err.Error(), "time limit") || !strings.Contains(err.Error(), "runs on") || files != nil {
		t.Errorf("files %v, err %v; want the time limit, and a target that runs on", files, err)
	}
	if _, statErr := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(statErr) {
		t.Errorf("partial core: %v; want not exist", statErr)
	}
}

// TestSnapshotCoreNoCore: a gdb that writes no core, or an empty one, is an error.
func TestSnapshotCoreNoCore(t *testing.T) {
	for _, size := range []int{-1, 0} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		o := coreOpts(t, &fakeDebugger{out: "gcore failed"}, "/bin/sh", size)
		_, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
		if err == nil || !strings.Contains(err.Error(), "no core") {
			t.Errorf("a core of %d bytes: %v; want an error that says no core", size, err)
		}
		if _, statErr := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(statErr) {
			t.Errorf("a core of %d bytes: file %v; want not exist", size, statErr)
		}
	}
}

// TestSnapshotCoreSameProcess: the PID must keep its start time after the dump, as for
// a stack snapshot.
func TestSnapshotCoreSameProcess(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{during: func() { p.set(7, 1, "other", 999, 1, 1, 1, 1, 1) }}
	o := coreOpts(t, d, "/bin/sh", 1<<20)
	_, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	if err == nil || !strings.Contains(err.Error(), "another start time") {
		t.Errorf("err %v; want another start time", err)
	}
	if _, statErr := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(statErr) {
		t.Errorf("core file: %v; want not exist", statErr)
	}
}

// elfCore is a minimal ELF64 core. filesz is the PT_LOAD size. The file holds the
// headers plus load bytes of the segment, so a filesz past that length is a cut core.
func elfCore(filesz, load int) []byte {
	const eh, ph = 64, 56
	b := make([]byte, eh+ph+load)
	copy(b, []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), 1})
	binary.LittleEndian.PutUint16(b[16:], uint16(elf.ET_CORE))
	binary.LittleEndian.PutUint16(b[18:], uint16(elf.EM_AARCH64))
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint64(b[32:], eh)
	binary.LittleEndian.PutUint16(b[52:], eh)
	binary.LittleEndian.PutUint16(b[54:], ph)
	binary.LittleEndian.PutUint16(b[56:], 1)
	binary.LittleEndian.PutUint32(b[eh:], uint32(elf.PT_LOAD))
	binary.LittleEndian.PutUint32(b[eh+4:], 4)
	binary.LittleEndian.PutUint64(b[eh+8:], eh+ph)
	binary.LittleEndian.PutUint64(b[eh+32:], uint64(filesz))
	binary.LittleEndian.PutUint64(b[eh+40:], uint64(filesz))
	binary.LittleEndian.PutUint64(b[eh+48:], 1)
	return b
}

// TestSnapshotCoreWhole: a cut core, or a gdb write warning, is an error. The file
// does not stay. A whole core is accepted.
func TestSnapshotCoreWhole(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	d := &fakeDebugger{out: "Saved corefile"}
	o := coreOpts(t, d, "/bin/sh", -1)
	cut := elfCore(4096, 0)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		os.WriteFile(filepath.Join(o.Dir, "core"), cut, 0o600)
		return d.run(context.Background(), "", nil, "")
	}
	if _, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta); err == nil || !strings.Contains(err.Error(), "cut") {
		t.Fatalf("cut core: %v; want an error that says cut", err)
	}
	if _, err := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(err) {
		t.Errorf("cut core file: %v; want not exist", err)
	}

	p = newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	warn := "warning: writing note section (No space left on device)\nSaved corefile"
	d = &fakeDebugger{out: warn}
	o = coreOpts(t, d, "/bin/sh", -1)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		os.WriteFile(filepath.Join(o.Dir, "core"), elfCore(8, 8), 0o600)
		return d.run(context.Background(), "", nil, "")
	}
	if _, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta); err == nil || !strings.Contains(err.Error(), "No space left on device") {
		t.Fatalf("write warning: %v; want the warning in the error", err)
	}
	if _, err := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(err) {
		t.Errorf("warned core file: %v; want not exist", err)
	}
}

// coreLimit runs one core with a file length, a resident size, a swap size, a max
// size, and a free-space reading.
func coreLimit(t *testing.T, fileKB, rssKB, swapKB, maxCore, free int64, freeErr error) (string, map[string][]byte, error) {
	t.Helper()
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	if fileKB > 0 {
		p.vmSize(7, fileKB)
	}
	p.statusKB(7, "VmRSS", rssKB) // 0 replaces the default of p.add: no resident size
	if swapKB > 0 {
		p.statusKB(7, "VmSwap", swapKB)
	}
	d := &fakeDebugger{}
	o := coreOpts(t, d, "/bin/sh", 1<<20)
	o.MaxCore = maxCore
	o.Free = func(string) (int64, error) { return free, freeErr }
	files, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	return d.name, files, err
}

// TestSnapshotCoreLimits: too much memory, or too little free disk, fails before the
// dump and names both numbers (L3 criterion 3).
func TestSnapshotCoreLimits(t *testing.T) {
	// live.maxCoreSize limits the resident size plus swap (issue #91): 2 MiB + 1 MiB of
	// swap is over 2 MiB, and the error names both numbers.
	mem, swap, maxCore := int64(2<<20), int64(1<<20), int64(2<<20)
	name, files, err := coreLimit(t, (8<<20)>>10, mem>>10, swap>>10, maxCore, 1<<40, nil)
	if err == nil || files != nil || name != "" || !strings.Contains(err.Error(), "live.maxCoreSize") ||
		!strings.Contains(err.Error(), "resident size plus swap") ||
		!strings.Contains(err.Error(), strconv.FormatInt(mem+swap, 10)) || !strings.Contains(err.Error(), strconv.FormatInt(maxCore, 10)) {
		t.Errorf("debugger %q, files %v, err %v; want both numbers, and no dump", name, files, err)
	}
	// A Go target with a large address range and little data gets its dump.
	name, _, err = coreLimit(t, (1<<30)>>10, (1<<20)>>10, 0, maxCore, 1<<40, nil)
	if err != nil || name != "gdb" {
		t.Errorf("VmSize 1 GiB, resident 1 MiB, limit 2 MiB: debugger %q, err %v; want the dump", name, err)
	}

	// Free space between the memory size and twice that size must still fail.
	mem, free := int64(1<<20), int64(1<<20)+int64(1<<19)
	name, files, err = coreLimit(t, mem>>10, mem>>10, 0, 2<<20, free, nil)
	if err == nil || files != nil || name != "" || !strings.Contains(err.Error(), "free space") ||
		!strings.Contains(err.Error(), strconv.FormatInt(free, 10)) || !strings.Contains(err.Error(), strconv.FormatInt(2*mem, 10)) {
		t.Errorf("debugger %q, files %v, err %v; want the free space and twice the memory size, and no dump", name, files, err)
	}

	name, _, err = coreLimit(t, 0, 0, 0, 2<<20, 1<<40, nil)
	if err == nil || name != "" || !strings.Contains(err.Error(), "memory size") {
		t.Errorf("debugger %q, err %v; want a missing memory size, and no dump", name, err)
	}
	name, _, err = coreLimit(t, (1<<20)>>10, (1<<20)>>10, 0, 2<<20, 0, fmt.Errorf("statfs failed"))
	if err == nil || name != "" || !strings.Contains(err.Error(), "free space") {
		t.Errorf("debugger %q, err %v; want the free-space error, and no dump", name, err)
	}

	name, _, err = coreLimit(t, (1<<20)>>10, (1<<20)>>10, 0, 2<<20, 4<<20, nil)
	if err != nil || name != "gdb" {
		t.Errorf("debugger %q, err %v; want the dump", name, err)
	}

	// The free-space check uses resident plus swap, not the file length.
	// 1 MiB file, 1 MiB resident, 1 MiB swap, 3 MiB free: twice the disk estimate is 4 MiB.
	file, disk := int64(1<<20), int64(2<<20)
	free = int64(3 << 20)
	name, files, err = coreLimit(t, file>>10, (1<<20)>>10, (1<<20)>>10, 8<<20, free, nil)
	if err == nil || files != nil || name != "" || !strings.Contains(err.Error(), "free space") ||
		!strings.Contains(err.Error(), strconv.FormatInt(2*disk, 10)) || strings.Contains(err.Error(), strconv.FormatInt(file, 10)) {
		t.Errorf("debugger %q, files %v, err %v; want twice the resident size plus swap, not the file length", name, files, err)
	}
}

// TestSnapshotCoreFile: the core file is deleted after the upload, also after a failed
// one, and a dump refuses when the folder has less free space than twice the memory
// size (L3 criterion 17).
func TestSnapshotCoreFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "core")
	if err := os.WriteFile(path, []byte("core-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FinishCore(path, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("after the upload: %v; want not exist", err)
	}

	if err := os.WriteFile(path, []byte("core-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FinishCore(path, func() error { return fmt.Errorf("upload failed") }); err == nil || !strings.Contains(err.Error(), "upload failed") {
		t.Fatalf("err %v; want the upload error", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("after a failed upload: %v; want not exist", err)
	}

	stuck := filepath.Join(dir, "stuck")
	if err := os.Mkdir(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "x"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FinishCore(stuck, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "remains") {
		t.Errorf("err %v; want the file remains", err)
	}

	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	o := coreOpts(t, &fakeDebugger{}, "/bin/sh", -1)
	o.Run = func(context.Context, string, []string, string) (string, error) {
		if werr := os.WriteFile(filepath.Join(o.Dir, "core"), []byte("partial"), 0o600); werr != nil {
			t.Fatal(werr)
		}
		return "", fmt.Errorf("gdb: %w", ErrTimeLimit)
	}
	if _, _, err := Core(t.Context(), p.fs(), cid, "", o, coreMeta); err == nil {
		t.Fatal("want the time limit")
	}
	if _, err := os.Stat(filepath.Join(o.Dir, "core")); !os.IsNotExist(err) {
		t.Errorf("partial core: %v; want not exist", err)
	}

	mem, free := int64(1<<20), int64(1<<20)+int64(1<<19)
	name, files, err := coreLimit(t, mem>>10, mem>>10, 0, 2<<20, free, nil)
	if err == nil || files != nil || name != "" || !strings.Contains(err.Error(), strconv.FormatInt(free, 10)) ||
		!strings.Contains(err.Error(), strconv.FormatInt(2*mem, 10)) {
		t.Errorf("debugger %q, files %v, err %v; want both numbers, and no dump", name, files, err)
	}
	if n, err := freeSpace(t.TempDir()); err != nil || n <= 0 {
		t.Errorf("freeSpace = %d, %v; want the free bytes of the folder", n, err)
	}
}

// TestCoreDumpLimit: with no liveness probe, gdb still stops. The limit is twice the
// estimate, and never later than the core Job deadline of 300s.
func TestCoreDumpLimit(t *testing.T) {
	// The cap is 30 s under the Job deadline, so the Job can still delete the core and
	// report after gdb is killed (review of #87).
	// gdb needs 70 to 170 ms to start and detach, so the limit is twice the estimate plus
	// 1 s. A tiny target gets 1 s, not twice a few milliseconds.
	if CoreDumpLimit(10*time.Second) != 21*time.Second {
		t.Errorf("10s estimate: %s; want 21s", CoreDumpLimit(10*time.Second))
	}
	if got := CoreDumpLimit(12 * time.Millisecond); got != time.Second+24*time.Millisecond {
		t.Errorf("12ms estimate: %s; want 1.024s", got)
	}
	if CoreDumpLimit(200*time.Second) != 270*time.Second {
		t.Errorf("200s estimate: %s; want the 270s cap", CoreDumpLimit(200*time.Second))
	}
	if CoreDumpLimit(0) != 270*time.Second {
		t.Errorf("no estimate: %s; want the 270s cap", CoreDumpLimit(0))
	}
	if d := deadline(Spec{Kind: "core"}); time.Duration(d)*time.Second-CoreDumpLimit(0) != 30*time.Second {
		t.Errorf("core Job deadline %ds; want 30s more than the cap", d)
	}
}

// TestCoreRunLimit: with no Run, CorePID kills gdb at CoreDumpLimit of the estimate from
// the resident size plus swap.
func TestCoreRunLimit(t *testing.T) {
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, (64<<20)>>10)
	o := SnapshotOptions{DumpRate: 128 << 20}
	if got := coreRunLimit(p.fs(), 7, o); got != 2*time.Second {
		t.Errorf("64 MiB at 128 MiB/s: %s; want twice 0.5 s plus 1 s", got)
	}
	if got := coreRunLimit(p.fs(), 7, SnapshotOptions{}); got != 270*time.Second {
		t.Errorf("no rate: %s; want the 270s cap", got)
	}
}

// TestCoreResult: the Job uploads the folder of a crash after the dump: core, binary, and
// root/. Then it deletes all three, also after a failed upload. A failed dump uploads
// nothing.
func TestCoreResult(t *testing.T) {
	for _, upErr := range []error{nil, fmt.Errorf("upload failed")} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		os.Symlink("/app/target", filepath.Join(p.dir, "7", "exe"))
		o := coreOpts(t, &fakeDebugger{}, "/bin/sh", 1<<20)
		o.Copy = func(_ int, dir string) (string, []byte, []Skip, error) {
			os.MkdirAll(filepath.Join(dir, "app"), 0o755)
			return "/bin/sh", nil, nil, os.WriteFile(filepath.Join(dir, "app", "target"), []byte("ELF-target"), 0o600)
		}
		var sent string
		var layout []string
		files, err := CoreResult(t.Context(), p.fs(), cid, "", o, coreMeta, func(dir string) error {
			sent = dir
			for _, name := range []string{"core", "binary", "root/app/target"} {
				if _, serr := os.Stat(filepath.Join(dir, name)); serr == nil {
					layout = append(layout, name)
				}
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "binary")); string(b) != "ELF-target" {
				t.Errorf("binary holds %q; want the copy of the executable in root/", b)
			}
			return upErr
		})
		if sent != o.Dir || !slices.Equal(layout, []string{"core", "binary", "root/app/target"}) {
			t.Errorf("upload got %q with %v; want the folder with core, binary, and root/", sent, layout)
		}
		for _, name := range []string{"core", "binary", "root"} {
			if _, serr := os.Stat(filepath.Join(o.Dir, name)); !os.IsNotExist(serr) {
				t.Errorf("after the upload (err %v): %s %v; want it deleted", upErr, name, serr)
			}
		}
		if upErr == nil && (err != nil || files["card.md"] == nil) {
			t.Errorf("files %v, err %v; want the card", files, err)
		}
		if upErr != nil && (err == nil || !strings.Contains(err.Error(), "upload failed") || files != nil) {
			t.Errorf("files %v, err %v; want the upload error", files, err)
		}
	}
	p := newFakeProc(t)
	p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
	called := false
	_, err := CoreResult(t.Context(), p.fs(), cid, "", coreOpts(t, &fakeDebugger{}, "/bin/sh", -1), coreMeta,
		func(string) error { called = true; return nil })
	if err == nil || called {
		t.Errorf("err %v, upload called %v; want the dump error and no upload", err, called)
	}
}
