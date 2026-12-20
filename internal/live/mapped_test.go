package live

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// copyMaps returns a Copy that writes files at their paths in dir, and returns maps and
// skipped, as CopyFiles does. The executable of the fake process 7 is /usr/bin/checkout.
func copyMaps(t *testing.T, p *fakeProc, maps string, files map[string]string, skipped []Skip) func(int, string) (string, []byte, []Skip, error) {
	t.Helper()
	if err := os.Symlink("/usr/bin/checkout", filepath.Join(p.dir, "7", "exe")); err != nil {
		t.Fatal(err)
	}
	return func(_ int, dir string) (string, []byte, []Skip, error) {
		for path, body := range files {
			dst := filepath.Join(dir, path)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return "", nil, nil, err
			}
			if err := os.WriteFile(dst, []byte(body), 0o755); err != nil {
				return "", nil, nil, err
			}
		}
		return filepath.Join(dir, "usr", "bin", "checkout"), []byte(maps), skipped, nil
	}
}

// liveKinds are the kinds of live result with a mapped list.
var liveKinds = []string{"stacks", "core"}

// liveOpts returns the options of a stacks or a core result, with d as the debugger.
func liveOpts(t *testing.T, kind string, d *fakeDebugger) SnapshotOptions {
	if kind == "core" {
		return coreOpts(t, d, "", 3<<20)
	}
	d.out = fixture(t, "gdb-uaf.txt")
	o := snapshotOpts(d, "", nil)
	o.Dir = t.TempDir()
	return o
}

// take runs a stacks or a core result on the fake process 7.
func take(t *testing.T, kind string, p *fakeProc, o SnapshotOptions) map[string][]byte {
	t.Helper()
	var files map[string][]byte
	var err error
	if kind == "core" {
		files, _, err = Core(t.Context(), p.fs(), cid, "", o, coreMeta)
	} else {
		files, _, err = Snapshot(t.Context(), p.fs(), cid, "", o, stacksMeta)
	}
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return files
}

func newProc7(t *testing.T) *fakeProc {
	p := newFakeProc(t)
	p.add(7, 1, "checkout", cgroupOf(cid), 20, 1000, 3, 100)
	return p
}

// mappedByPath returns the mapped entries of meta.json by path. An entry listed twice
// fails the test.
func mappedByPath(t *testing.T, kind string, m ResultMeta) map[string]analyse.Mapped {
	t.Helper()
	by := map[string]analyse.Mapped{}
	for _, e := range m.Mapped {
		if _, ok := by[e.Path]; ok {
			t.Errorf("%s: %s is listed twice", kind, e.Path)
		}
		by[e.Path] = e
	}
	return by
}

const testMaps = "10-20 r-xp 00000000 00:1f 1 /usr/bin/checkout\n" +
	"20-30 r--p 00001000 00:1f 1 /usr/bin/checkout\n" +
	"30-40 r-xp 00000000 00:1f 2 /lib/libc.so.6\n" +
	"40-50 r-xp 00000000 00:1f 3 /lib/libgone.so (deleted)\n" +
	"50-60 rwxp 00000000 00:00 0 \n" +
	"60-70 r-xp 00000000 00:00 0                          [vdso]\n" +
	"70-80 r-xp 00000000 00:01 9 /memfd:jit (deleted)\n" +
	"80-90 r-xp 00000000 00:1f 4 /lib/libskip.so\n" +
	"90-a0 r-xp 00000000 00:1f 5 /lib/libbig.so\n" +
	"a0-b0 r--p 00000000 00:1f 6 /lib/data.bin\n"

// TestLiveMetaMapped: BL6 criterion 5. meta.json of a stacks or a core result lists each
// executable mapping once, with its build ID from the copy, and at most 512. It counts
// executable memory as a crash does: [vdso] does not count, and a memfd is not listed.
// The hashes of all files keep the total limit MappedHashTotal.
func TestLiveMetaMapped(t *testing.T) {
	old := analyse.MappedHashTotal
	analyse.MappedHashTotal = analyse.HashLimits{Size: 8, Time: 30 * time.Second}
	t.Cleanup(func() { analyse.MappedHashTotal = old })
	files := map[string]string{"usr/bin/checkout": "CHECKOUT", "lib/libc.so.6": "LIBC", "lib/libbig.so": "BIGBIGBIG"}
	skipped := []Skip{{"/lib/libgone.so", "deleted: the file is gone from its path"}, {"/lib/libskip.so", "over the limit of 512 files"}}
	for _, kind := range liveKinds {
		p := newProc7(t)
		o := liveOpts(t, kind, &fakeDebugger{})
		o.Copy = copyMaps(t, p, testMaps, files, skipped)
		m := metaOf(t, take(t, kind, p, o))
		if len(m.Mapped) != 5 {
			t.Errorf("%s: mapped %+v, want 5 files", kind, m.Mapped)
		}
		by := mappedByPath(t, kind, m)
		if exe := by["/usr/bin/checkout"]; !exe.Exe || m.Build == nil || exe.ID != m.Build.ID || exe.ID != sha("CHECKOUT") {
			t.Errorf("%s: executable %+v, want exe with the build ID %+v", kind, exe, m.Build)
		}
		if libc := by["/lib/libc.so.6"]; libc.ID != sha("LIBC") || libc.Exe {
			t.Errorf("%s: libc %+v, want the hash of its copy", kind, libc)
		}
		for path, want := range map[string]string{"/lib/libgone.so": "deleted", "/lib/libskip.so": "over the limit of 512 files",
			"/lib/libbig.so": "over the total hash limit"} {
			if e := by[path]; e.ID != "" || !strings.Contains(e.None, want) {
				t.Errorf("%s: %s %+v, want no build ID and the reason %q", kind, path, e, want)
			}
		}
		for _, no := range []string{"/memfd:jit", "/lib/data.bin", "[vdso]"} {
			if _, ok := by[no]; ok {
				t.Errorf("%s: %s is in the mapped list", kind, no)
			}
		}
		if m.ExecMemory == nil || *m.ExecMemory != (analyse.ExecMemory{NoFile: 1, Deleted: 1, Memfd: 1}) {
			t.Errorf("%s: exec memory %+v, want 1 with no file, 1 deleted, 1 memfd", kind, m.ExecMemory)
		}
	}

	maps := testMaps
	for i := range 600 {
		maps += fmt.Sprintf("%x-%x r-xp 00000000 00:1f %d /usr/lib/lib%d.so\n", 0x1000+2*i, 0x1001+2*i, 100+i, i)
	}
	p := newProc7(t)
	o := liveOpts(t, "stacks", &fakeDebugger{})
	o.Copy = copyMaps(t, p, maps, files, nil)
	if m := metaOf(t, take(t, "stacks", p, o)); len(m.Mapped) != analyse.MaxMapped {
		t.Errorf("%d mapped files, want %d", len(m.Mapped), analyse.MaxMapped)
	}
}

// TestLiveMappedCut: a stacks or a core result with 513 executable mappings lists 512. It
// says so on the card and in meta.json, with the note of the crash side (issue 144).
func TestLiveMappedCut(t *testing.T) {
	maps := testMaps
	for i := range 508 { // testMaps has 5 mapped files, so 513 in all
		maps += fmt.Sprintf("%x-%x r-xp 00000000 00:1f %d /usr/lib/lib%d.so\n", 0x1000+2*i, 0x1001+2*i, 100+i, i)
	}
	const note = "mapped: 1 more files over the limit of 512 are not listed"
	for _, kind := range liveKinds {
		p := newProc7(t)
		o := liveOpts(t, kind, &fakeDebugger{})
		o.Copy = copyMaps(t, p, maps, map[string]string{"usr/bin/checkout": "CHECKOUT"}, nil)
		files := take(t, kind, p, o)
		m := metaOf(t, files)
		if len(m.Mapped) != analyse.MaxMapped || m.MappedMore != 1 || !slices.Contains(m.Errors, note) {
			t.Errorf("%s: %d mapped, %d more, errors %q; want 512, 1 more, and %q", kind, len(m.Mapped), m.MappedMore, m.Errors, note)
		}
		if card := string(files["card.md"]); !strings.Contains(card, "LIMIT    "+note) {
			t.Errorf("%s: the card has no LIMIT line:\n%s", kind, card)
		}
	}
	// 512 mappings are not cut.
	p := newProc7(t)
	o := liveOpts(t, "stacks", &fakeDebugger{})
	o.Copy = copyMaps(t, p, strings.TrimSuffix(maps, fmt.Sprintf("%x-%x r-xp 00000000 00:1f %d /usr/lib/lib%d.so\n", 0x1000+2*507, 0x1001+2*507, 100+507, 507)),
		map[string]string{"usr/bin/checkout": "CHECKOUT"}, nil)
	files := take(t, "stacks", p, o)
	if m := metaOf(t, files); len(m.Mapped) != analyse.MaxMapped || m.MappedMore != 0 || strings.Contains(string(files["card.md"]), "LIMIT    mapped") {
		t.Errorf("512 mappings: %d mapped, %d more; want 512, no note, and no LIMIT line", len(m.Mapped), m.MappedMore)
	}
}

// TestLiveMappedCleanedPath: reviewer addition 2. Two files whose paths clean to the same
// text. The file with a control character gets the reason and no build ID, never the ID
// of the other file, as at a crash.
func TestLiveMappedCleanedPath(t *testing.T) {
	maps := "10-20 r-xp 00000000 00:1f 1 /usr/bin/checkout\n" +
		"30-40 r-xp 00000000 00:1f 2 /lib/x\x01.so\n" +
		"50-60 r-xp 00000000 00:1f 3 /lib/x?.so\n"
	files := map[string]string{"usr/bin/checkout": "CHECKOUT", "lib/x\x01.so": "ODD", "lib/x?.so": "GOOD"}
	for _, kind := range liveKinds {
		p := newProc7(t)
		o := liveOpts(t, kind, &fakeDebugger{})
		o.Copy = copyMaps(t, p, maps, files, nil)
		m := metaOf(t, take(t, kind, p, o))
		if len(m.Mapped) != 3 {
			t.Fatalf("%s: mapped %+v, want the executable and two files", kind, m.Mapped)
		}
		odd, good := m.Mapped[1], m.Mapped[2]
		if odd.Path != "/lib/x?.so" || odd.ID != "" || !strings.Contains(odd.None, "control characters") {
			t.Errorf("%s: the file with a control character: %+v, want the reason and no build ID", kind, odd)
		}
		if good.Path != "/lib/x?.so" || good.ID != sha("GOOD") {
			t.Errorf("%s: the file /lib/x?.so: %+v, want its own build ID %s", kind, good, sha("GOOD"))
		}
	}
}

// slowHash replaces readBuildIDs with a hash that waits until its context ends, and
// records when it starts.
func slowHash(t *testing.T, started *time.Time) {
	t.Helper()
	old := readBuildIDs
	readBuildIDs = func(ctx context.Context, root *os.Root, rels []string, each, total analyse.HashLimits) []analyse.Build {
		*started = time.Now()
		<-ctx.Done()
		return analyse.ReadBuildIDs(ctx, root, rels, each, total)
	}
	t.Cleanup(func() { readBuildIDs = old })
}

// TestLiveMappedSlowHash: reviewer addition 1. A hash that reaches the time margin
// before the Job deadline does not stop the result. The stacks result keeps its card and
// crash.json, the core result goes up, and each file with no build ID has a reason.
func TestLiveMappedSlowHash(t *testing.T) {
	var started time.Time
	slowHash(t, &started)
	files := map[string]string{"usr/bin/checkout": "CHECKOUT", "lib/libc.so.6": "LIBC", "lib/libbig.so": "BIGBIGBIG"}
	limit := 300 * time.Millisecond
	for _, kind := range liveKinds {
		p := newProc7(t)
		o := liveOpts(t, kind, &fakeDebugger{})
		o.Copy = copyMaps(t, p, testMaps, files, nil)
		o.Deadline = time.Now().Add(hashMargin + limit)
		uploaded := false
		type result struct {
			files map[string][]byte
			err   error
		}
		done := make(chan result, 1)
		go func() {
			var r result
			if kind == "core" {
				r.files, r.err = CoreResult(context.Background(), p.fs(), cid, "", o, coreMeta, func(string) error { uploaded = true; return nil })
			} else {
				r.files, _, r.err = Snapshot(context.Background(), p.fs(), cid, "", o, stacksMeta)
			}
			done <- r
		}()
		var r result
		select {
		case r = <-done:
		case <-time.After(limit + 5*time.Second):
			t.Fatalf("%s: still runs after %s, want it to stop at the margin of %s", kind, limit+5*time.Second, limit)
		}
		if r.err != nil {
			t.Fatalf("%s: %v", kind, r.err)
		}
		if !strings.Contains(string(r.files["card.md"]), "PAUSE    ") {
			t.Errorf("%s: no card:\n%s", kind, r.files["card.md"])
		}
		if _, ok := r.files["crash.json"]; kind == "stacks" && !ok {
			t.Errorf("stacks: no crash.json")
		}
		if kind == "core" && !uploaded {
			t.Errorf("core: no upload")
		}
		m := metaOf(t, r.files)
		by := mappedByPath(t, kind, m)
		for _, path := range []string{"/lib/libc.so.6", "/lib/libbig.so"} {
			if e := by[path]; e.ID != "" || !strings.Contains(e.None, "30 s") {
				t.Errorf("%s: %s %+v, want no build ID and a reason that names 30 s", kind, path, e)
			}
		}
		if m.ExecMemory == nil {
			t.Errorf("%s: no count of executable memory", kind)
		}
	}
}

var pauseLine = regexp.MustCompile(`PAUSE    ([0-9]+) ms`)

// TestLiveHashAfterResume: reviewer addition 1. The hash of the mapped files starts after
// the Job resumed the target, so it never adds to the pause, and PAUSE on the card does
// not hold the time of the hash.
func TestLiveHashAfterResume(t *testing.T) {
	var started time.Time
	old := readBuildIDs
	hashTime := 400 * time.Millisecond
	readBuildIDs = func(ctx context.Context, root *os.Root, rels []string, each, total analyse.HashLimits) []analyse.Build {
		if started.IsZero() {
			started = time.Now() // the first hash
		}
		time.Sleep(hashTime)
		return analyse.ReadBuildIDs(ctx, root, rels, each, total)
	}
	t.Cleanup(func() { readBuildIDs = old })
	files := map[string]string{"usr/bin/checkout": "CHECKOUT", "lib/libc.so.6": "LIBC"}
	for _, kind := range liveKinds {
		p := newProc7(t)
		var resumed time.Time
		started = time.Time{}
		o := liveOpts(t, kind, &fakeDebugger{during: func() { setState(p, "T") }})
		o.Resume = func(int) error { resumed = time.Now(); setState(p, "S"); return nil }
		o.Copy = copyMaps(t, p, testMaps, files, nil)
		f := take(t, kind, p, o)
		if resumed.IsZero() || started.IsZero() || !started.After(resumed) {
			t.Errorf("%s: the hash started at %s, the target was resumed at %s: want the hash after the resume", kind,
				started.Format(time.StampMicro), resumed.Format(time.StampMicro))
		}
		card := string(f["card.md"])
		pause := pauseLine.FindStringSubmatch(card)
		if pause == nil {
			t.Fatalf("%s: no PAUSE line:\n%s", kind, card)
		}
		if ms, _ := strconv.Atoi(pause[1]); time.Duration(ms)*time.Millisecond >= hashTime {
			t.Errorf("%s: PAUSE %s ms holds the hash of %s", kind, pause[1], hashTime)
		}
		var c struct{ Threads []json.RawMessage }
		if kind == "stacks" && (json.Unmarshal(f["crash.json"], &c) != nil || len(c.Threads) == 0) {
			t.Errorf("stacks: crash.json has no threads")
		}
	}
}
