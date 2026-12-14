package analyse

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Fixed limits for an executable that the target controls. The node agent that reads it
// is privileged, so no limit comes from the file.
const (
	maxProgHeaders = 256
	maxSectHeaders = 4096
	maxNoteBytes   = 4 << 10  // notes read for each file
	maxGoInfoBytes = 64 << 20 // bytes that debug/elf can read from one file
	maxText        = 300      // runes of a name, path, or version from the target
	cardIDRunes    = 12       // runes of a build ID on a card
	cardTextRunes  = 80       // runes of a module or a version on a card
)

// ELF constants that debug/elf also has. This file must not use debug/elf before the
// header check.
const (
	ptNote       = 4
	ntGNUBuildID = 3
	ntGoBuildID  = 4
)

// Build names the build of an executable. Every string is text from the target.
type Build struct {
	ID       string `json:"id,omitempty"`   // gnu:<hex>, go:<id>, or sha256:<hex>
	None     string `json:"none,omitempty"` // why there is no ID
	Module   string `json:"module,omitempty"`
	Version  string `json:"version,omitempty"`
	Revision string `json:"revision,omitempty"`
	Modified bool   `json:"modified,omitempty"`
}

// HashLimits bound the hash of a file with no build ID note.
type HashLimits struct {
	Size int64
	Time time.Duration
}

// DefaultHashLimits: 512 MiB is maxMappedFile of the crash helper. SHA-256 reads at least
// 100 MiB each second, so 10 s leaves a margin for a busy node.
var DefaultHashLimits = HashLimits{Size: 512 << 20, Time: 10 * time.Second}

// readGoInfo is buildinfo.Read. Tests replace it to see whether debug/elf read a file.
var readGoInfo = buildinfo.Read

// ReadBuild reads the build ID and the Go build information of the file at path. It
// checks the ELF header before debug/elf sees the file. A file with no build ID note gets
// the hash of the whole file within limits, or a reason in None.
func ReadBuild(ctx context.Context, path string, limits HashLimits) Build {
	f, st, err := openRegular(path)
	if err != nil {
		return Build{None: Clip(err.Error())}
	}
	defer f.Close()
	b := Build{ID: noteID(f, st.Size())}
	if _, err := checkHeader(f, st.Size()); err == nil {
		if info, err := readGoInfo(&budgetReader{f, maxGoInfoBytes}); err == nil {
			b.Module, b.Version = Clip(info.Main.Path), Clip(info.Main.Version)
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					b.Revision = Clip(s.Value)
				case "vcs.modified":
					b.Modified = s.Value == "true"
				}
			}
		}
	}
	if b.ID == "" {
		b.ID, b.None = hashFile(ctx, f, st.Size(), limits)
	}
	return b
}

// noteID returns the build ID from the notes after the header check, or "". A Go build
// ID comes before a GNU build ID.
func noteID(f io.ReaderAt, size int64) string {
	h, err := checkHeader(f, size)
	if err != nil {
		return ""
	}
	switch goID, gnuID := h.notes(f); {
	case goID != "":
		return Clip("go:" + goID)
	case gnuID != nil:
		return Clip("gnu:" + hex.EncodeToString(gnuID))
	}
	return ""
}

// IsGo reports whether the file at path is a Go executable. It checks the ELF header
// before debug/elf sees the file.
func IsGo(path string) bool {
	f, st, err := openRegular(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := checkHeader(f, st.Size()); err != nil {
		return false
	}
	_, err = readGoInfo(&budgetReader{f, maxGoInfoBytes})
	return err == nil
}

var errNotRegular = errors.New("not a regular file")

// openRegular opens a regular file and never blocks: a FIFO or a device is refused before
// the open, the open does not wait, and the open file is checked again. A symbolic link,
// such as /proc/<pid>/exe, counts as the file that it names.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	if st, err := os.Stat(path); err != nil {
		return nil, nil, err
	} else if !st.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

var errBudget = fmt.Errorf("debug/elf read over %d MiB", maxGoInfoBytes>>20)

// budgetReader fails after left bytes in total. debug/elf allocates only as it reads, so
// the budget also bounds its memory.
type budgetReader struct {
	r    io.ReaderAt
	left int64
}

func (b *budgetReader) ReadAt(p []byte, off int64) (int, error) {
	if int64(len(p)) > b.left {
		b.left = 0
		return 0, errBudget
	}
	n, err := b.r.ReadAt(p, off)
	b.left -= int64(n)
	return n, err
}

// Line is the text of the BUILD line of a card. The build ID stops after 12 characters.
func (b *Build) Line() string {
	var parts []string
	if b.Module != "" {
		parts = append(parts, strings.TrimSpace("go "+cardText(b.Module)+" "+cardText(b.Version)))
	}
	if b.Revision != "" {
		r := "vcs " + cut(b.Revision, 7)
		if b.Modified {
			r += " (modified)"
		}
		parts = append(parts, r)
	}
	switch {
	case b.ID != "" && len([]rune(b.ID)) > cardIDRunes:
		parts = append(parts, cut(b.ID, cardIDRunes)+"...")
	case b.ID != "":
		parts = append(parts, b.ID)
	case b.None != "":
		parts = append(parts, "none: "+b.None)
	}
	return strings.Join(parts, ", ")
}

// cardText cuts a module or a version to cardTextRunes. meta.json keeps maxText.
func cardText(s string) string {
	if r := []rune(s); len(r) > cardTextRunes {
		return string(r[:cardTextRunes-1]) + "…"
	}
	return s
}

func cut(s string, n int) string {
	r := []rune(s)
	return string(r[:min(len(r), n)])
}

// CleanName replaces control and format characters with "?". Text from the target goes
// into cards for an agent.
func CleanName(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return '?'
		}
		return c
	}, strings.ToValidUTF8(s, "?"))
}

// Clip cleans text from the target, and cuts it to 300 runes.
func Clip(s string) string {
	r := []rune(CleanName(s))
	if len(r) > maxText {
		return string(r[:maxText-1]) + "…"
	}
	return string(r)
}

type elfHeader struct {
	bo        binary.ByteOrder
	is64      bool
	phoff     uint64
	phentsize uint64
	phnum     uint64
}

var errBadELF = errors.New("bad ELF header")

// checkHeader reads the ELF header with plain byte reads. It refuses a bad header, more
// than maxProgHeaders program headers, and more than maxSectHeaders section headers.
func checkHeader(r io.ReaderAt, size int64) (elfHeader, error) {
	var b [64]byte
	n, _ := r.ReadAt(b[:], 0)
	if n < 52 || string(b[:4]) != "\x7fELF" || b[6] != 1 {
		return elfHeader{}, errBadELF
	}
	h := elfHeader{bo: binary.LittleEndian}
	switch b[5] {
	case 1:
	case 2:
		h.bo = binary.BigEndian
	default:
		return elfHeader{}, errBadELF
	}
	var shoff, ehsize, shentsize, shnum, wantEh, wantPh, wantSh uint64
	bo := h.bo
	switch b[4] {
	case 1:
		h.phoff, shoff = uint64(bo.Uint32(b[28:])), uint64(bo.Uint32(b[32:]))
		ehsize, h.phentsize, h.phnum = uint64(bo.Uint16(b[40:])), uint64(bo.Uint16(b[42:])), uint64(bo.Uint16(b[44:]))
		shentsize, shnum = uint64(bo.Uint16(b[46:])), uint64(bo.Uint16(b[48:]))
		wantEh, wantPh, wantSh = 52, 32, 40
	case 2:
		if n < 64 {
			return elfHeader{}, errBadELF
		}
		h.is64 = true
		h.phoff, shoff = bo.Uint64(b[32:]), bo.Uint64(b[40:])
		ehsize, h.phentsize, h.phnum = uint64(bo.Uint16(b[52:])), uint64(bo.Uint16(b[54:])), uint64(bo.Uint16(b[56:]))
		shentsize, shnum = uint64(bo.Uint16(b[58:])), uint64(bo.Uint16(b[60:]))
		wantEh, wantPh, wantSh = 64, 56, 64
	default:
		return elfHeader{}, errBadELF
	}
	fits := func(off, n, entsize uint64) bool { return off <= uint64(size) && n*entsize <= uint64(size)-off }
	switch {
	case ehsize != wantEh:
		return elfHeader{}, errBadELF
	case h.phnum > maxProgHeaders:
		return elfHeader{}, fmt.Errorf("%d program headers, over the limit of %d", h.phnum, maxProgHeaders)
	case shnum > maxSectHeaders:
		return elfHeader{}, fmt.Errorf("%d section headers, over the limit of %d", shnum, maxSectHeaders)
	case shnum == 0 && shoff != 0:
		// The real count is in section header 0, and can be 2^32.
		return elfHeader{}, errors.New("an extended count of section headers")
	case h.phnum > 0 && (h.phentsize != wantPh || !fits(h.phoff, h.phnum, wantPh)):
		return elfHeader{}, errBadELF
	case shnum > 0 && (shentsize != wantSh || !fits(shoff, shnum, wantSh)):
		return elfHeader{}, errBadELF
	}
	return h, nil
}

// notes reads the PT_NOTE program headers, at most maxNoteBytes of notes in all, and
// returns the Go build ID and the GNU build ID.
func (h elfHeader) notes(r io.ReaderAt) (goID string, gnuID []byte) {
	left := uint64(maxNoteBytes)
	ph := make([]byte, h.phentsize)
	for i := range h.phnum {
		if left == 0 {
			break
		}
		if _, err := r.ReadAt(ph, int64(h.phoff+i*h.phentsize)); err != nil {
			return goID, gnuID
		}
		if h.bo.Uint32(ph) != ptNote {
			continue
		}
		off, size, align := uint64(h.bo.Uint32(ph[4:])), uint64(h.bo.Uint32(ph[16:])), uint64(h.bo.Uint32(ph[28:]))
		if h.is64 {
			off, size, align = h.bo.Uint64(ph[8:]), h.bo.Uint64(ph[32:]), h.bo.Uint64(ph[48:])
		}
		b := make([]byte, min(size, left))
		left -= uint64(len(b))
		if off > 1<<62 {
			continue
		}
		n, _ := r.ReadAt(b, int64(off))
		g, gnu := parseBuildNotes(b[:n], h.bo, align)
		if goID == "" {
			goID = g
		}
		if gnuID == nil {
			gnuID = gnu
		}
	}
	return goID, gnuID
}

// parseBuildNotes reads the notes that fit whole in b. A segment aligned to 8 pads each
// name and description to 8 bytes, every other one to 4.
func parseBuildNotes(b []byte, bo binary.ByteOrder, align uint64) (goID string, gnuID []byte) {
	if align != 8 {
		align = 4
	}
	up := func(n uint64) uint64 { return (n + align - 1) &^ (align - 1) }
	for uint64(len(b)) >= 12 {
		namesz, descsz, typ := uint64(bo.Uint32(b)), uint64(bo.Uint32(b[4:])), bo.Uint32(b[8:])
		descOff := up(12 + namesz)
		descEnd := descOff + descsz
		if descEnd > uint64(len(b)) {
			break
		}
		name, desc := strings.TrimRight(string(b[12:12+namesz]), "\x00"), b[descOff:descEnd]
		switch {
		case name == "Go" && typ == ntGoBuildID && goID == "":
			goID = strings.TrimRight(string(desc), "\x00")
		case name == "GNU" && typ == ntGNUBuildID && gnuID == nil && len(desc) > 0:
			gnuID = desc
		}
		b = b[min(up(descEnd), uint64(len(b))):]
	}
	return goID, gnuID
}

// hashFile returns the SHA-256 of the first size bytes of f, or the reason why not.
func hashFile(ctx context.Context, f io.ReaderAt, size int64, limits HashLimits) (id, none string) {
	if size > limits.Size {
		return "", fmt.Sprintf("file over %d MiB", limits.Size>>20)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, limits.Time, fmt.Errorf("hash over %s", limits.Time))
	defer cancel()
	h := sha256.New()
	r := io.NewSectionReader(f, 0, size)
	buf := make([]byte, 1<<20)
	for {
		if ctx.Err() != nil {
			return "", Clip(context.Cause(ctx).Error())
		}
		n, err := r.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			return "sha256:" + hex.EncodeToString(h.Sum(nil)), ""
		}
		if err != nil {
			return "", Clip("hash: " + err.Error())
		}
	}
}
