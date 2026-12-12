package live

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sparseCore writes a file of length n with data only at the given offsets.
func sparseCore(t *testing.T, n int64, data map[int64][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "core")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(n); err != nil {
		t.Fatal(err)
	}
	for off, b := range data {
		if _, err := f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// TestWriteExtents: the Job sends the header, the data extents, and the end record. No
// data record has length 0, and the core comes back byte for byte (issue #91).
func TestWriteExtents(t *testing.T) {
	const n = 64 << 20
	data := map[int64][]byte{
		0:         bytes.Repeat([]byte("a"), 4096),
		32 << 20:  bytes.Repeat([]byte("b"), 1<<20),
		n - 65536: bytes.Repeat([]byte("c"), 65536),
	}
	core := sparseCore(t, n, data)
	var buf bytes.Buffer
	if err := WriteExtents(core, &buf); err != nil {
		t.Fatal(err)
	}
	s := buf.Bytes()
	if string(s[:8]) != "CTXEXTNT" || binary.LittleEndian.Uint32(s[8:]) != 1 || binary.LittleEndian.Uint32(s[12:]) != 0 {
		t.Fatalf("header % x; want CTXEXTNT, version 1, and 4 zero bytes", s[:16])
	}
	if len(s) > 8<<20 {
		t.Errorf("stream of %d bytes for a core with about 1 MiB of data", len(s))
	}
	// Walk the records: each data record has a length over 0, and the last is the end.
	for p := 16; ; {
		off, l := binary.LittleEndian.Uint64(s[p:]), binary.LittleEndian.Uint64(s[p+8:])
		p += 16
		if l == 0 {
			if off != n || p != len(s) {
				t.Errorf("end record at %d with length %d, %d bytes after it; want %d and none", p, off, len(s)-p, n)
			}
			break
		}
		p += int(l)
	}

	dst := filepath.Join(t.TempDir(), "core")
	if err := ReadExtents(bytes.NewReader(s), dst, ExtentLimits{Length: n, MaxData: n, MaxExtents: MaxExtents}); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(core)
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, want) {
		t.Error("the core after the round trip differs")
	}
}

// TestWriteExtentsEmpty: a core with no data is only the header and the end record.
func TestWriteExtentsEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteExtents(sparseCore(t, 1<<20, nil), &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 32 {
		t.Errorf("%d bytes; want the header and the end record, 32 bytes", buf.Len())
	}
}

// TestWriteExtentsTooMany: the Job refuses a core with more extents than the server
// reads. The extents are 64 MiB apart: APFS joins data regions with smaller gaps.
func TestWriteExtentsTooMany(t *testing.T) {
	data := map[int64][]byte{}
	for i := int64(0); i < 4; i++ {
		data[i<<26] = []byte("x")
	}
	err := writeExtents(sparseCore(t, 5<<26, data), &bytes.Buffer{}, 2)
	if err == nil || !strings.Contains(err.Error(), "extents") {
		t.Errorf("err %v; want too many extents", err)
	}
}
