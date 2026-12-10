package live

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// fakeS3 keeps the size of each object and part that it gets, and drops the bytes.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]int64 // key: size of a whole object
	parts   map[string]int64 // key: total size of its parts
	nparts  map[string]int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/")
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodHead:
	case r.Method == http.MethodPost && q.Has("uploads"):
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`, key)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		f.parts[key] += bodySize(r)
		f.nparts[key]++
		w.Header().Set("ETag", `"`+q.Get("partNumber")+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><ETag>"x"</ETag></CompleteMultipartUploadResult>`, key)
	case r.Method == http.MethodPut:
		f.objects[key] = bodySize(r)
	default:
		http.Error(w, "not in the fake", http.StatusNotImplemented)
	}
}

// bodySize reads the body and returns the size of the data. Over HTTP, minio-go signs each
// chunk, and the header gives the size without the signatures.
func bodySize(r *http.Request) int64 {
	n, _ := io.Copy(io.Discard, r.Body)
	if d, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err == nil {
		return d
	}
	return n
}

// TestUploadFileStreams: a core is larger than the memory limit of the Job, so the upload
// reads the file in parts. 512 MiB must upload with less than 128 MiB more heap.
func TestUploadFileStreams(t *testing.T) {
	const size = 512 << 20
	path := filepath.Join(t.TempDir(), "core")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(size) // sparse: no disk space
	f.Close()

	fake := &fakeS3{objects: map[string]int64{}, parts: map[string]int64{}, nparts: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4("k", "s", ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	stop, peaks := make(chan struct{}), make(chan uint64)
	go func() {
		var m runtime.MemStats
		var peak uint64
		for {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse)
			select {
			case <-stop:
				peaks <- peak
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	id := "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	err = UploadFile(t.Context(), c, "corectx", id, "core", path)
	close(stop)
	peak := <-peaks
	if err != nil {
		t.Fatal(err)
	}
	key := "corectx/live/" + id + "/core"
	got := fake.parts[key] + fake.objects[key]
	if got != size || fake.nparts[key] < 2 {
		t.Errorf("%s: %d bytes in %d parts, want %d bytes in parts", key, got, fake.nparts[key], size)
	}
	grew := (peak - min(peak, base.HeapInuse)) >> 20
	t.Logf("the heap grew by %d MiB", grew)
	if grew >= 128 {
		t.Errorf("the heap grew by %d MiB for a file of %d MiB, want less than 128 MiB", grew, size>>20)
	}
	if err := UploadFile(t.Context(), c, "corectx", "../x", "core", path); err == nil || !strings.Contains(err.Error(), "bad live ID") {
		t.Errorf("UploadFile with a bad ID: %v, want bad live ID", err)
	}
}
