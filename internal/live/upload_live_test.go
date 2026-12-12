//go:build live && linux

// TestLiveUploadSparseCore measures issue #91: a sparse Go core sent to S3 and back as it
// is, and as an extent stream, for a heap of ones and a heap of random bytes. Set CORECTX_TEST_S3,
// CORECTX_TEST_ROOT_KEY, and CORECTX_TEST_ROOT_SECRET.
package live

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// codec turns the core into an object, and an object back into a file at dst.
type codec struct {
	name string
	up   func(core string, w io.Writer) error              // nil: upload the file as it is
	down func(r io.Reader, dst string, length int64) error // nil: FGetObject
}

// The design measured gzip and zstd too (issue #91). Option d, decided, is the code of
// UploadCore and the MCP server.
var codecs = []codec{
	{name: "raw"},
	{name: "extents", up: WriteExtents, down: func(r io.Reader, dst string, length int64) error {
		return ReadExtents(r, dst, ExtentLimits{Length: length, MaxData: length, MaxExtents: MaxExtents})
	}},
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
					err = cd.down(o, got, length)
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
