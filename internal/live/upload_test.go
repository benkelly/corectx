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

	writeOnly bool            // refuse every request that is not a write, as a write-only key gets
	buckets   map[string]bool // if set, the buckets that exist. A write to another one fails
	denyPuts  bool            // refuse every write, as a key with no rights gets
	makes     int             // requests that create a bucket
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/")
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket, object, _ := strings.Cut(key, "/")
	isObject := object != ""
	if r.Method == http.MethodPut && !isObject {
		f.makes++
	}
	switch {
	case f.denyPuts:
		io.Copy(io.Discard, r.Body)
		s3Error(w, http.StatusForbidden, "AccessDenied")
	case f.writeOnly && r.Method != http.MethodPut && r.Method != http.MethodPost:
		s3Error(w, http.StatusForbidden, "AccessDenied")
	case f.buckets != nil && r.Method == http.MethodPut && !isObject:
		f.buckets[bucket] = true
	case f.buckets != nil && !f.buckets[bucket]:
		io.Copy(io.Discard, r.Body)
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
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
// reads the file in parts. 192 MiB of data must upload with less than 128 MiB more heap.
// The upload sends the extent stream: the header, one record, the data, the end record.
func TestUploadFileStreams(t *testing.T) {
	const data = 192 << 20
	path := filepath.Join(t.TempDir(), "core")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, zeroless{}, data); err != nil {
		t.Fatal(err)
	}
	f.Truncate(2 * data) // a hole after the data
	f.Close()
	const size = 16 + 16 + data + 16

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
	err = UploadCore(t.Context(), c, "corectx", id, path)
	close(stop)
	peak := <-peaks
	if err != nil {
		t.Fatal(err)
	}
	key := "corectx/live/" + id + "/core"
	got := fake.parts[key] + fake.objects[key]
	// ext4 reports the data exactly. APFS can add a little, never the hole of 192 MiB.
	if got < size || got > size+32<<20 || fake.nparts[key] < 2 {
		t.Errorf("%s: %d bytes in %d parts, want about %d bytes in parts", key, got, fake.nparts[key], size)
	}
	grew := (peak - min(peak, base.HeapInuse)) >> 20
	t.Logf("the heap grew by %d MiB", grew)
	if grew >= 128 {
		t.Errorf("the heap grew by %d MiB for a file of %d MiB, want less than 128 MiB", grew, size>>20)
	}
	if err := UploadCore(t.Context(), c, "corectx", "../x", path); err == nil || !strings.Contains(err.Error(), "bad live ID") {
		t.Errorf("UploadCore with a bad ID: %v, want bad live ID", err)
	}
}

// TestUploadCoreDir: the core goes up as an extent stream, and every other regular file
// of the folder as itself, under live/<id>/. A symlink does not go up.
func TestUploadCoreDir(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "root", "lib"), 0o755)
	os.WriteFile(filepath.Join(dir, "core"), []byte("core-data"), 0o600)
	os.WriteFile(filepath.Join(dir, "binary"), []byte("ELF"), 0o600)
	os.WriteFile(filepath.Join(dir, "root", "lib", "libc.so.6"), []byte("libc"), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(dir, "root", "lib", "link"))
	fake := &fakeS3{objects: map[string]int64{}, parts: map[string]int64{}, nparts: map[string]int{}}
	id := "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	if err := UploadCoreDir(t.Context(), fakeClient(t, fake), "corectx", id, dir); err != nil {
		t.Fatal(err)
	}
	key := func(name string) int64 {
		k := "corectx/live/" + id + "/" + name
		return fake.objects[k] + fake.parts[k]
	}
	if key("core") != 16+16+9+16 || key("binary") != 3 || key("root/lib/libc.so.6") != 4 {
		t.Errorf("objects %v, parts %v; want the extent stream of core, binary, and root/lib/libc.so.6", fake.objects, fake.parts)
	}
	if _, ok := fake.objects["corectx/live/"+id+"/root/lib/link"]; ok {
		t.Error("the symlink went up")
	}
	if err := UploadCoreDir(t.Context(), fakeClient(t, fake), "corectx", "../x", dir); err == nil || !strings.Contains(err.Error(), "bad live ID") {
		t.Errorf("a bad ID: %v; want bad live ID", err)
	}
}

// zeroless is an endless reader of the byte 0x5a, so the file has real data blocks.
type zeroless struct{}

func (zeroless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0x5a
	}
	return len(p), nil
}

func fakeClient(t *testing.T, f *fakeS3) *minio.Client {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4("k", "s", ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestUploadWriteOnlyKey: the write key of the live bucket can only write, so Upload must
// not ask whether the bucket exists. With a key that can, a missing bucket is created.
func TestUploadWriteOnlyKey(t *testing.T) {
	id := "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	files := map[string][]byte{"card.md": []byte("PING"), "meta.json": []byte("{}")}
	f := &fakeS3{objects: map[string]int64{}, writeOnly: true}
	if err := Upload(t.Context(), fakeClient(t, f), "corectx-live", id, files); err != nil {
		t.Fatalf("Upload with a write-only key: %v", err)
	}
	if len(f.objects) != 2 {
		t.Errorf("Upload with a write-only key wrote %v, want card.md and meta.json", f.objects)
	}
	f = &fakeS3{objects: map[string]int64{}, buckets: map[string]bool{}}
	if err := Upload(t.Context(), fakeClient(t, f), "corectx", id, files); err != nil {
		t.Fatalf("Upload to a missing bucket: %v", err)
	}
	if !f.buckets["corectx"] || f.objects["corectx/live/"+id+"/card.md"] != 4 {
		t.Errorf("Upload to a missing bucket: buckets %v, objects %v; want the bucket and card.md", f.buckets, f.objects)
	}
	// A denied write is an error, and no reason to create a bucket.
	f = &fakeS3{objects: map[string]int64{}, denyPuts: true}
	if err := Upload(t.Context(), fakeClient(t, f), "corectx-live", id, files); err == nil || f.makes != 0 {
		t.Errorf("Upload with a denied write: error %v, %d requests to create a bucket; want an error and none", err, f.makes)
	}
}
