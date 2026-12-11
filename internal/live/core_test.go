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
	"strings"
	"testing"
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
	goExe, _ := os.Executable() // the test binary is a Go binary
	for _, exe := range []string{"/bin/sh", goExe} {
		p := newFakeProc(t)
		p.add(7, 1, "spin", cgroupOf(cid), 20, 1000, 3, 100)
		d := &fakeDebugger{}
		o := coreOpts(t, d, exe, 3<<20)
		copied := ""
		o.Copy = func(_ int, dir string) (string, []Skip, error) { copied = dir; return exe, nil, nil }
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
