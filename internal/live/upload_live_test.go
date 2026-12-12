//go:build live && linux

// TestLiveUploadSparseCore measures issue #91: four ways to send a sparse Go core to S3
// and back, for a heap of ones and a heap of random bytes. Set CORECTX_TEST_S3,
// CORECTX_TEST_ROOT_KEY, and CORECTX_TEST_ROOT_SECRET.
package live

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"golang.org/x/sys/unix"
)

// codec turns the core into an object, and an object back into a file at dst.
type codec struct {
	name string
	up   func(core string, w io.Writer) error // nil: upload the file as it is
	down func(r io.Reader, dst string) error  // nil: FGetObject, as the MCP server does today
}

var codecs = []codec{
	{name: "raw"},
	{name: "gzip", up: func(core string, w io.Writer) error {
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		return copyClose(core, gz)
	}, down: func(r io.Reader, dst string) error {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		return writeSparse(gz, dst)
	}},
	{name: "zstd", up: func(core string, w io.Writer) error {
		z, _ := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
		return copyClose(core, z)
	}, down: func(r io.Reader, dst string) error {
		z, err := zstd.NewReader(r)
		if err != nil {
			return err
		}
		defer z.Close()
		return writeSparse(z, dst)
	}},
	{name: "extents", up: writeExtents, down: readExtents},
}

func copyClose(core string, w io.WriteCloser) error {
	f, err := os.Open(core)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(w, f); err != nil {
		return err
	}
	return w.Close()
}

// writeSparse writes r to dst, and skips each block of zeros, so the file stays sparse.
func writeSparse(r io.Reader, dst string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	buf, zero := make([]byte, 64<<10), make([]byte, 64<<10)
	var n int64
	for {
		k, err := io.ReadFull(r, buf)
		if k > 0 {
			if bytes.Equal(buf[:k], zero[:k]) {
				_, serr := f.Seek(int64(k), io.SeekCurrent)
				err = cmpErr(err, serr)
			} else if _, werr := f.Write(buf[:k]); werr != nil {
				return werr
			}
			n += int64(k)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return f.Truncate(n)
		}
		if err != nil {
			return err
		}
	}
}

func cmpErr(a, b error) error {
	if b != nil {
		return b
	}
	return a
}

// writeExtents sends each data extent as offset, length, and bytes. A last record with
// the file length and 0 ends the stream.
func writeExtents(core string, w io.Writer) error {
	f, err := os.Open(core)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	head := func(off, n int64) error {
		var h [16]byte
		binary.LittleEndian.PutUint64(h[:], uint64(off))
		binary.LittleEndian.PutUint64(h[8:], uint64(n))
		_, err := w.Write(h[:])
		return err
	}
	for off := int64(0); off < st.Size(); {
		data, err := unix.Seek(int(f.Fd()), off, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) {
			break // only a hole is left
		}
		if err != nil {
			return err
		}
		hole, err := unix.Seek(int(f.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if err := head(data, hole-data); err != nil {
			return err
		}
		if _, err := io.Copy(w, io.NewSectionReader(f, data, hole-data)); err != nil {
			return err
		}
		off = hole
	}
	return head(st.Size(), 0)
}

func readExtents(r io.Reader, dst string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		var h [16]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return err
		}
		off, n := int64(binary.LittleEndian.Uint64(h[:])), int64(binary.LittleEndian.Uint64(h[8:]))
		if n == 0 {
			return f.Truncate(off)
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(f, r, n); err != nil {
			return err
		}
	}
}

func fileSum(t *testing.T, path string) (sum [32]byte, length, disk int64) {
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
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, st.Size, st.Blocks * 512
}

func TestLiveUploadSparseCore(t *testing.T) {
	if os.Getenv("CORECTX_TEST_S3") == "" {
		t.Skip("set CORECTX_TEST_S3 and the root keys")
	}
	c, err := minio.New(os.Getenv("CORECTX_TEST_S3"), &minio.Options{Region: "us-east-1",
		Creds: credentials.NewStaticV4(os.Getenv("CORECTX_TEST_ROOT_KEY"), os.Getenv("CORECTX_TEST_ROOT_SECRET"), "")})
	if err != nil {
		t.Fatal(err)
	}
	const bucket = "corectx-m91"
	if err := c.MakeBucket(t.Context(), bucket, minio.MakeBucketOptions{}); err != nil {
		if ok, _ := c.BucketExists(t.Context(), bucket); !ok {
			t.Fatal(err)
		}
	}

	measureUpload(t, c, bucket, "ones", goHoldSrc)
	measureUpload(t, c, bucket, "random", randHoldSrc)
}

// randHoldSrc holds 64 MiB of random bytes: the worst case for compression. The heap
// of goHoldSrc holds only ones: the best case.
const randHoldSrc = `package main
import ("crypto/rand"; "time")
func main() {
	b := make([]byte, 64<<20)
	rand.Read(b)
	time.Sleep(time.Hour)
}
`

func measureUpload(t *testing.T, c *minio.Client, bucket, heap, code string) {
	t.Helper()
	pid, _ := goRun(t, code)
	p, err := ReadProc(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, _, err := CorePID(t.Context(), os.DirFS("/proc"), pid, p.Start, "test", coreOptions(dir, 20*time.Second), ResultMeta{Kind: "core"}); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(dir, "core")
	want, length, disk := fileSum(t, core)
	t.Logf("CORE heap=%s length=%d disk=%d RSS=%d", heap, length, disk, p.RSSKB<<10)

	opts := minio.PutObjectOptions{PartSize: 16 << 20}
	for run := 1; run <= 3; run++ {
		for _, cd := range codecs {
			key := fmt.Sprintf("m91/%s-%s-%d", heap, cd.name, run)
			start := time.Now()
			if cd.up == nil {
				f, err := os.Open(core)
				if err != nil {
					t.Fatal(err)
				}
				_, err = c.PutObject(t.Context(), bucket, key, f, length, opts)
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			} else {
				pr, pw := io.Pipe()
				go func() { pw.CloseWithError(cd.up(core, pw)) }()
				if _, err := c.PutObject(t.Context(), bucket, key, pr, -1, opts); err != nil {
					t.Fatal(err)
				}
			}
			up := time.Since(start)
			st, err := c.StatObject(t.Context(), bucket, key, minio.StatObjectOptions{})
			if err != nil {
				t.Fatal(err)
			}

			got := filepath.Join(t.TempDir(), "core")
			start = time.Now()
			if cd.down == nil {
				err = c.FGetObject(t.Context(), bucket, key, got, minio.GetObjectOptions{})
			} else {
				var o *minio.Object
				if o, err = c.GetObject(t.Context(), bucket, key, minio.GetObjectOptions{}); err == nil {
					err = cd.down(o, got)
					o.Close()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			downT := time.Since(start)
			sum, glen, gdisk := fileSum(t, got)
			if sum != want || glen != length {
				t.Fatalf("%s: the core after the round trip differs", cd.name)
			}
			t.Logf("M91 heap=%s run=%d codec=%s object=%d up=%s down=%s cache_disk=%d",
				heap, run, cd.name, st.Size, up.Round(time.Millisecond), downT.Round(time.Millisecond), gdisk)
			c.RemoveObject(t.Context(), bucket, key, minio.RemoveObjectOptions{})
			os.Remove(got)
		}
	}
}
