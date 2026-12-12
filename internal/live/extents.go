package live

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// The extent stream of a live core (issue #91): a header, then each data extent as
// offset, length, and bytes, then an end record with the file length and a length of 0.
const (
	extentMagic   = "CTXEXTNT"
	extentVersion = 1
	// CoreFormat names the stream in meta.json.
	CoreFormat = "extents/1"
	// MaxExtents is the most extents that a Job writes and the MCP server reads.
	MaxExtents = 1 << 20
	// MaxCoreLength is the longest core file that the MCP server rebuilds.
	MaxCoreLength = 1 << 40
)

// WriteExtents writes the extent stream of the core at path to w. It finds the data
// with SEEK_DATA and SEEK_HOLE, so it reads no hole.
func WriteExtents(path string, w io.Writer) error {
	return writeExtents(path, w, MaxExtents)
}

func writeExtents(path string, w io.Writer, limit int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	head := make([]byte, 16)
	copy(head, extentMagic)
	binary.LittleEndian.PutUint32(head[8:], extentVersion)
	if _, err := w.Write(head); err != nil {
		return err
	}
	record := func(off, n int64) error {
		var r [16]byte
		binary.LittleEndian.PutUint64(r[:], uint64(off))
		binary.LittleEndian.PutUint64(r[8:], uint64(n))
		_, err := w.Write(r[:])
		return err
	}
	size, count := st.Size(), 0
	for off := int64(0); off < size; {
		data, err := unix.Seek(int(f.Fd()), off, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) {
			break // only a hole is left
		}
		hole := size
		if errors.Is(err, syscall.EINVAL) {
			data = off // the file system has no SEEK_DATA: send the rest as data
		} else if err != nil {
			return err
		} else if hole, err = unix.Seek(int(f.Fd()), data, unix.SEEK_HOLE); err != nil {
			return err
		}
		if hole <= data {
			break
		}
		if count++; count > limit {
			return fmt.Errorf("the core has more than %d extents", limit)
		}
		if err := record(data, hole-data); err != nil {
			return err
		}
		if _, err := io.Copy(w, io.NewSectionReader(f, data, hole-data)); err != nil {
			return err
		}
		off = hole
	}
	return record(size, 0)
}

// ExtentLimits are the checks of ReadExtents. Length is the file length from meta.json.
type ExtentLimits struct {
	Length, MaxData int64
	MaxExtents      int
}

// ReadExtents rebuilds a sparse core at dst from an extent stream that a Job wrote. It
// refuses a stream that breaks a rule of the design, and then deletes dst.
func ReadExtents(r io.Reader, dst string, lim ExtentLimits) (err error) {
	if lim.Length < 0 || lim.Length > MaxCoreLength {
		return fmt.Errorf("a core length of %d bytes is over 1 TiB", lim.Length)
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	short := func(e error) error {
		if errors.Is(e, io.EOF) || errors.Is(e, io.ErrUnexpectedEOF) {
			return errors.New("the extent stream is short")
		}
		return e
	}
	var head [16]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return short(err)
	}
	if string(head[:8]) != extentMagic || !bytes.Equal(head[12:], make([]byte, 4)) {
		return errors.New("the core has no extent header")
	}
	if v := binary.LittleEndian.Uint32(head[8:]); v != extentVersion {
		return fmt.Errorf("extent format version %d; this server reads version %d", v, extentVersion)
	}
	var end, data int64
	for count := 0; ; count++ {
		var rec [16]byte
		if _, err := io.ReadFull(r, rec[:]); err != nil {
			return short(err)
		}
		off, n := binary.LittleEndian.Uint64(rec[:]), binary.LittleEndian.Uint64(rec[8:])
		if n == 0 {
			var b [1]byte
			if _, err := io.ReadFull(r, b[:]); err == nil {
				if off == uint64(lim.Length) {
					return errors.New("bytes after the end record")
				}
				return errors.New("an extent of length 0 before the end")
			}
			if off != uint64(lim.Length) {
				return fmt.Errorf("the end record has length %d; meta.json says %d", off, lim.Length)
			}
			return f.Truncate(lim.Length)
		}
		if count >= lim.MaxExtents {
			return fmt.Errorf("the core has more than %d extents", lim.MaxExtents)
		}
		if off < uint64(end) {
			return errors.New("the extents are out of order or overlap")
		}
		if off > uint64(lim.Length) || n > uint64(lim.Length)-off {
			return fmt.Errorf("an extent ends past the core length of %d bytes", lim.Length)
		}
		if data += int64(n); data > lim.MaxData {
			return fmt.Errorf("the core has more than %d bytes of data, the limit of live.maxCoreSize", lim.MaxData)
		}
		if _, err := f.Seek(int64(off), io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(f, r, int64(n)); err != nil {
			return short(err)
		}
		end = int64(off + n)
	}
}
