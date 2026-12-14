package analyse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	rdebug "runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/benkelly/corectx/internal/testbin"
)

// note returns one ELF note with 4-byte padding.
func note(name string, typ uint32, desc []byte) []byte {
	le := binary.LittleEndian
	b := le.AppendUint32(nil, uint32(len(name)+1))
	b = le.AppendUint32(b, uint32(len(desc)))
	b = le.AppendUint32(b, typ)
	b = append(b, name...)
	b = append(b, make([]byte, 4-len(name)%4)...)
	b = append(b, desc...)
	return append(b, make([]byte, (4-len(desc)%4)%4)...)
}

// elf64 returns a little-endian ELF64 executable with phnum program headers and shnum
// section headers. The first program header is a PT_NOTE with notes, if notes is not
// nil. Every other header is zero. The file holds all the headers, so only the limits
// on the counts refuse it.
func elf64(phnum, shnum uint16, notes []byte) []byte {
	le := binary.LittleEndian
	h := make([]byte, 64)
	copy(h, "\x7fELF\x02\x01\x01")
	le.PutUint16(h[16:], 2)  // ET_EXEC
	le.PutUint16(h[18:], 62) // EM_X86_64
	le.PutUint32(h[20:], 1)
	le.PutUint16(h[52:], 64)
	le.PutUint16(h[54:], 56)
	le.PutUint16(h[56:], phnum)
	le.PutUint16(h[58:], 64)
	le.PutUint16(h[60:], shnum)
	phs := make([]byte, 56*int(phnum))
	if phnum > 0 {
		le.PutUint64(h[32:], 64) // e_phoff
	}
	if notes != nil && phnum > 0 {
		le.PutUint32(phs, 4) // PT_NOTE
		le.PutUint64(phs[8:], uint64(64+len(phs)))
		le.PutUint64(phs[32:], uint64(len(notes)))
		le.PutUint64(phs[40:], uint64(len(notes)))
		le.PutUint64(phs[48:], 4)
	}
	b := append(append(h, phs...), notes...)
	if shnum > 0 {
		le.PutUint64(b[40:], uint64(len(b))) // e_shoff
		b = append(b, make([]byte, 64*int(shnum))...)
	}
	return b
}

func writeFile(t *testing.T, b []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "binary")
	if err := os.WriteFile(path, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func sha256Of(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

var gnuID = []byte{0x3c, 0x4f, 0x2a, 0x9e, 0x8b, 0x1d, 0x7c, 0x6a, 0x5f, 0x4e, 0x3d, 0x2c, 0x1b, 0x0a, 0x9f, 0x8e, 0x7d, 0x6c, 0x5b, 0x4a}

func TestBuildIDGNU(t *testing.T) {
	path := writeFile(t, elf64(1, 0, note("GNU", 3, gnuID)))
	if b := ReadBuild(t.Context(), path, DefaultHashLimits); b.ID != "gnu:"+hex.EncodeToString(gnuID) {
		t.Errorf("ID %q, want gnu:%x", b.ID, gnuID)
	}

	// A C binary from gcc, against readelf -n.
	if runtime.GOOS != "linux" {
		t.Skip("gcc builds an ELF file only on Linux")
	}
	for _, tool := range []string{"gcc", "readelf"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "app.c"), filepath.Join(dir, "app")
	if err := os.WriteFile(src, []byte("int main(void) { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("gcc", "-Wl,--build-id=sha1", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("gcc: %v\n%s", err, out)
	}
	out, err := exec.Command("readelf", "-n", bin).Output()
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`Build ID: ([0-9a-f]+)`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("readelf -n shows no build ID:\n%s", out)
	}
	if b := ReadBuild(t.Context(), bin, DefaultHashLimits); b.ID != "gnu:"+string(m[1]) {
		t.Errorf("ID %q, want gnu:%s from readelf -n", b.ID, m[1])
	}
}

func TestBuildInfoGo(t *testing.T) {
	path, rev := testbin.Go(t)
	out, err := exec.Command("go", "tool", "buildid", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	b := ReadBuild(t.Context(), path, DefaultHashLimits)
	if want := "go:" + strings.TrimSpace(string(out)); b.ID != want {
		t.Errorf("ID %q, want %q", b.ID, want)
	}
	if b.Module != testbin.Module || !strings.HasPrefix(b.Version, testbin.Tag) || b.Revision != rev || !b.Modified {
		t.Errorf("build %+v, want module %s, version %s, revision %s, modified", b, testbin.Module, testbin.Tag, rev)
	}
	line := b.Line()
	for _, want := range []string{"go " + testbin.Module + " " + testbin.Tag, "vcs " + rev[:7], b.ID[:min(len(b.ID), 12)] + "..."} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q does not contain %q", line, want)
		}
	}
	if strings.Contains(line, b.ID) {
		t.Errorf("line %q holds the whole ID; want 12 characters", line)
	}
}

func TestBuildIDHash(t *testing.T) {
	for name, b := range map[string][]byte{
		"ELF with no note":          elf64(0, 0, nil),
		"ELF with no build ID note": elf64(1, 0, note("GNU", 1, []byte{1, 0, 0, 0})),
	} {
		path := writeFile(t, b)
		if got := ReadBuild(t.Context(), path, DefaultHashLimits); got.ID != sha256Of(t, path) || got.None != "" {
			t.Errorf("%s: build %+v, want ID %s", name, got, sha256Of(t, path))
		}
	}
}

// noControl reports a control or format character in any line of s.
func noControl(t *testing.T, what, s string) {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if strings.ContainsFunc(l, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
			t.Errorf("%s has raw text from the target: %q", what, l)
		}
	}
}

func TestBuildIDHostileELF(t *testing.T) {
	// The header check comes before debug/elf, which buildinfo uses.
	read := 0
	readGoInfo = func(r io.ReaderAt) (*rdebug.BuildInfo, error) { read++; return buildinfo.Read(r) }
	t.Cleanup(func() { readGoInfo = buildinfo.Read })

	gnu := note("GNU", 3, gnuID)
	for _, tc := range []struct {
		name    string
		file    []byte
		refused bool
	}{
		{"note over 4 KiB", elf64(1, 0, note("GNU", 3, bytes.Repeat([]byte{0xab}, 5000))), false},
		{"GNU note after 4 KiB of notes", elf64(1, 0, append(note("XX", 1, make([]byte, 4096)), gnu...)), false},
		{"bad ELF header", []byte("\x7fELF\x02\x01\x01\x00garbage"), true},
		{"65,535 program headers", elf64(0xffff, 0, gnu), true},
		{"4,097 section headers", elf64(1, 4097, gnu), true},
		{"not ELF", []byte("#!/bin/sh\n"), true},
	} {
		read = 0
		path := writeFile(t, tc.file)
		b := ReadBuild(t.Context(), path, DefaultHashLimits)
		if b.ID != sha256Of(t, path) {
			t.Errorf("%s: build %+v, want only the hash %s", tc.name, b, sha256Of(t, path))
		}
		if tc.refused && read > 0 {
			t.Errorf("%s: buildinfo read the file; want a refusal before debug/elf", tc.name)
		}
	}

	// Control characters in the version string of a Go binary.
	path, _ := testbin.Go(t)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clean := info.Main.Version                  // v1.8.2+dirty
	hostile := clean[:len(clean)-4] + "\x1b[2J" // the same length, so the binary stays whole
	if len(clean) < len(testbin.Tag)+4 || !bytes.Contains(body, []byte(clean)) {
		t.Fatalf("the binary does not hold the version %q", clean)
	}
	path = writeFile(t, bytes.ReplaceAll(body, []byte(clean), []byte(hostile)))
	b := ReadBuild(t.Context(), path, DefaultHashLimits)
	if !strings.HasPrefix(b.ID, "go:") || !strings.HasPrefix(b.Version, testbin.Tag) || strings.Contains(b.Version, "\x1b") {
		t.Errorf("build %+v, want a go: ID and a clean version", b)
	}
	c := Crash{Runtime: "go", Process: "checkout", Signal: "SIGSEGV", Build: &b,
		Threads: []Thread{{ID: "1", Crashing: true, Frames: []Frame{{Func: "main.main", File: "main.go", Line: 3}}}}}
	card := c.Card()
	if !strings.Contains(card, "\nBUILD    go "+testbin.Module) {
		t.Errorf("card has no BUILD line:\n%s", card)
	}
	noControl(t, "card", card)
}

// countReader counts the bytes that debug/elf reads.
type countReader struct {
	r io.ReaderAt
	n *int64
}

func (c countReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	*c.n += int64(n)
	return n, err
}

// bigStrtab returns a sparse ELF64 file of 480 MiB with 2 section headers. The section
// header string table claims 470 MiB, so debug/elf would read 470 MiB of it.
func bigStrtab(t *testing.T) string {
	t.Helper()
	le := binary.LittleEndian
	b := elf64(0, 2, nil)
	shoff := le.Uint64(b[40:])
	le.PutUint16(b[62:], 1)        // e_shstrndx
	sh := b[shoff+64:]             // section header 1
	le.PutUint32(sh[4:], 3)        // SHT_STRTAB
	le.PutUint64(sh[24:], 4096)    // sh_offset
	le.PutUint64(sh[32:], 470<<20) // sh_size
	path := writeFile(t, b)
	if err := os.Truncate(path, 480<<20); err != nil { // sparse: no real disk use
		t.Fatal(err)
	}
	return path
}

// TestBuildIDGoInfoBudget: debug/elf reads at most maxGoInfoBytes of a file, and the hash
// still reads the whole file.
func TestBuildIDGoInfoBudget(t *testing.T) {
	path := bigStrtab(t)
	var n int64
	readGoInfo = func(r io.ReaderAt) (*rdebug.BuildInfo, error) { return buildinfo.Read(countReader{r, &n}) }
	t.Cleanup(func() { readGoInfo = buildinfo.Read })

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	b := ReadBuild(t.Context(), path, DefaultHashLimits)
	runtime.ReadMemStats(&after)
	if b.Module != "" || b.Version != "" || b.ID != sha256Of(t, path) {
		t.Errorf("build %+v, want no Go information and the hash %s", b, sha256Of(t, path))
	}
	if n > maxGoInfoBytes {
		t.Errorf("debug/elf read %d MiB, over the budget of %d MiB", n>>20, maxGoInfoBytes>>20)
	}
	// debug/elf grows its slice as it reads, so it allocates about 4 times what it reads.
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 5*maxGoInfoBytes {
		t.Errorf("ReadBuild allocated %d MiB, want at most %d MiB", alloc>>20, 5*maxGoInfoBytes>>20)
	}

	n = 0
	if IsGo(path) || n > maxGoInfoBytes {
		t.Errorf("IsGo read %d MiB, want false within the budget of %d MiB", n>>20, maxGoInfoBytes>>20)
	}
}

// TestBuildIDFIFO: a FIFO gives a reason at once, and never blocks.
func TestBuildIDFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "binary")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// A writer ends a blocked open, so a failed test does not leave the reader behind.
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
	type result struct {
		b    Build
		isGo bool
	}
	done := make(chan result, 1)
	go func() { done <- result{ReadBuild(t.Context(), path, DefaultHashLimits), IsGo(path)} }()
	select {
	case r := <-done:
		if r.b.ID != "" || r.b.None == "" || r.isGo {
			t.Errorf("build %+v, IsGo %v; want no ID, a reason, and false", r.b, r.isGo)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadBuild or IsGo blocked on a FIFO for 5 s")
	}

	// A link to a regular file still works: the Job reads /proc/<pid>/exe.
	file := writeFile(t, elf64(0, 0, nil))
	link := filepath.Join(t.TempDir(), "exe")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if b := ReadBuild(t.Context(), link, DefaultHashLimits); b.ID != sha256Of(t, file) {
		t.Errorf("link to a regular file: build %+v, want the hash %s", b, sha256Of(t, file))
	}
}

// TestBuildLineLength: the card cuts the module and the version to 80 characters. meta.json
// keeps 300.
func TestBuildLineLength(t *testing.T) {
	long := func(r string) string { return Clip(strings.Repeat(r, 400)) }
	b := Build{ID: "gnu:3c4f2a9e8b1d", Module: long("m"), Version: long("v")}
	line := b.Line()
	if m, v := strings.Count(line, "m"), strings.Count(line, "v"); m > 80 || v > 80 || m == 0 || v == 0 {
		t.Errorf("line has %d runes of the module and %d of the version, want 1 to 80 each: %q", m, v, line)
	}
	j, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var m Build
	if err := json.Unmarshal(j, &m); err != nil || len([]rune(m.Module)) != 300 || len([]rune(m.Version)) != 300 {
		t.Errorf("meta.json %s: want the module and the version with 300 runes each", j)
	}
}

func TestBuildIDHashLimits(t *testing.T) {
	if DefaultHashLimits != (HashLimits{Size: 512 << 20, Time: 10 * time.Second}) {
		t.Errorf("DefaultHashLimits %+v, want 512 MiB and 10 s", DefaultHashLimits)
	}
	path := writeFile(t, nil)
	if err := os.Truncate(path, 2<<20); err != nil { // sparse: no real disk use
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		limits HashLimits
		ctx    func() context.Context
		none   string
	}{
		{"over the size", HashLimits{Size: 1 << 20, Time: 10 * time.Second}, t.Context, "file over 1 MiB"},
		{"over the time", HashLimits{Size: 512 << 20, Time: time.Nanosecond}, t.Context, "hash over 1ns"},
		{"the caller stops", DefaultHashLimits, func() context.Context {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(errDeadlineForTest)
			return ctx
		}, errDeadlineForTest.Error()},
	} {
		b := ReadBuild(tc.ctx(), path, tc.limits)
		if b.ID != "" || !strings.Contains(b.None, tc.none) {
			t.Errorf("%s: build %+v, want no ID and the reason %q", tc.name, b, tc.none)
		}
		if line := b.Line(); !strings.Contains(line, "none: "+b.None) || b.None == "" {
			t.Errorf("%s: line %q, want none: and the reason", tc.name, line)
		}
	}
	if b := ReadBuild(t.Context(), path, DefaultHashLimits); b.ID != sha256Of(t, path) {
		t.Errorf("under the limits: build %+v, want the hash", b)
	}
}

var errDeadlineForTest = errors.New("the Job deadline is less than 30 s away")

// TestMappedHashTotal: the hashes of all mapped files of one crash share one limit of time
// and bytes. A file over it gets no build ID and a reason. The limits of each file stay,
// and a file with a note needs no hash, so it keeps its build ID.
func TestMappedHashTotal(t *testing.T) {
	if MappedHashTotal != (HashLimits{Size: 1 << 30, Time: 30 * time.Second}) {
		t.Errorf("MappedHashTotal %+v, want 1 GiB and 30 s", MappedHashTotal)
	}
	old := readGoInfo
	readGoInfo = func(io.ReaderAt) (*buildinfo.BuildInfo, error) {
		t.Error("debug/elf read a mapped file")
		return nil, errors.New("no")
	}
	t.Cleanup(func() { readGoInfo = old })
	dir := t.TempDir()
	file := func(name string, b []byte, size int64) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if size > 0 {
			os.Truncate(p, size)
		}
		return p
	}
	withNote := file("note.so", elf64(1, 0, note("GNU", 3, gnuID)), 0)
	first := file("first.so", nil, 1<<20)
	second := file("second.so", []byte("x"), 1<<20)
	big := file("big.so", nil, 3<<20)
	fifo := filepath.Join(dir, "fifo.so")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rel := func(paths ...string) []string {
		var r []string
		for _, p := range paths {
			if p != "" {
				p = filepath.Base(p)
			}
			r = append(r, p)
		}
		return r
	}
	each := HashLimits{Size: 2 << 20, Time: 10 * time.Second}
	got := ReadBuildIDs(t.Context(), root, rel(first, second, withNote, big, "", fifo),
		each, HashLimits{Size: 3 << 19, Time: 10 * time.Second})
	want := []struct{ id, none string }{
		{sha256Of(t, first), ""},
		{"", "over the total hash limit of 1 MiB for all mapped files"},
		{"gnu:" + hex.EncodeToString(gnuID), ""},
		{"", "file over 2 MiB"},
		{"", ""},
		{"", "not a regular file"},
	}
	if len(got) != len(want) {
		t.Fatalf("%d builds, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].ID != w.id || !strings.Contains(got[i].None, w.none) || (w.none == "") != (got[i].None == "") {
			t.Errorf("file %d: build %+v, want ID %q and reason %q", i, got[i], w.id, w.none)
		}
	}
	got = ReadBuildIDs(t.Context(), root, rel(first, withNote), each, HashLimits{Size: 1 << 30, Time: time.Nanosecond})
	if got[0].ID != "" || !strings.Contains(got[0].None, "hash over the total limit of 1ns for all mapped files") {
		t.Errorf("over the total time: build %+v, want no ID and the reason", got[0])
	}
	if got[1].ID != "gnu:"+hex.EncodeToString(gnuID) {
		t.Errorf("a note after the total time: build %+v, want the GNU build ID", got[1])
	}
}

// TestReadBuildIDsLinks: ReadBuildIDs never follows a link in the folder, also a link
// that stays inside it.
func TestReadBuildIDsLinks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "real.so"), []byte("REAL"), 0o600)
	os.Symlink("real.so", filepath.Join(dir, "link.so"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	got := ReadBuildIDs(t.Context(), root, []string{"link.so", "real.so"}, DefaultHashLimits, MappedHashTotal)
	if got[0].ID != "" || got[0].None == "" {
		t.Errorf("a link: build %+v, want a reason and no build ID", got[0])
	}
	if got[1].ID != sha256Of(t, filepath.Join(dir, "real.so")) {
		t.Errorf("the file: build %+v, want its hash", got[1])
	}
}
