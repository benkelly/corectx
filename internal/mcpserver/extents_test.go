package mcpserver

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// objectS3 serves a fixed set of objects in one bucket: a list, a HEAD, and a GET.
type objectS3 map[string][]byte

func (o objectS3) ServeHTTP(w http.ResponseWriter, r *http.Request) { o.serve(w, r, nil) }

// sizedS3 lists the size in sizes for a key in sizes, and serves the full body.
type sizedS3 struct {
	objectS3
	sizes map[string]int
}

func (o sizedS3) ServeHTTP(w http.ResponseWriter, r *http.Request) { o.serve(w, r, o.sizes) }

func (o objectS3) serve(w http.ResponseWriter, r *http.Request, sizes map[string]int) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.URL.Query().Has("list-type") {
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for k := range o {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		fmt.Fprint(w, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
		for _, k := range keys {
			size, ok := sizes[k]
			if !ok {
				size = len(o[k])
			}
			fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size><ETag>"e"</ETag><LastModified>2026-12-07T14:17:03.000Z</LastModified></Contents>`, k, size)
		}
		fmt.Fprint(w, `</ListBucketResult>`)
		return
	}
	b, ok := o[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
		return
	}
	w.Header().Set("Last-Modified", "Mon, 07 Dec 2026 14:17:03 GMT")
	w.Header().Set("ETag", `"e"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method != http.MethodHead {
		w.Write(b)
	}
}

// extents builds a stream: the header, then each record as offset, length, and that
// many bytes of 'x'. A record with length 0 has no data.
func extents(header string, records ...[2]int64) []byte {
	var b bytes.Buffer
	b.WriteString(header)
	for _, r := range records {
		binary.Write(&b, binary.LittleEndian, uint64(r[0]))
		binary.Write(&b, binary.LittleEndian, uint64(r[1]))
		b.Write(bytes.Repeat([]byte("x"), int(r[1])))
	}
	return b.Bytes()
}

const goodHeader = "CTXEXTNT\x01\x00\x00\x00\x00\x00\x00\x00"

// TestFetchExtentsRefused: the MCP server refuses an extent stream that a Job wrote
// wrong, and leaves no file in its cache (L3 criterion 23).
func TestFetchExtentsRefused(t *testing.T) {
	const n = 1 << 20
	meta := func(format string, length int64) []byte {
		b, _ := json.Marshal(map[string]any{"kind": "core", "coreFormat": format, "coreLength": length})
		return b
	}
	ok := extents(goodHeader, [2]int64{0, 10}, [2]int64{4096, 20}, [2]int64{n, 0})
	for _, tc := range []struct {
		name, want string
		meta       []byte
		core       []byte
	}{
		{"a good stream", "", meta("extents/1", n), ok},
		{"another magic text", "header", meta("extents/1", n), extents("CTXEXTNX\x01\x00\x00\x00\x00\x00\x00\x00", [2]int64{n, 0})},
		{"another version", "version", meta("extents/1", n), extents("CTXEXTNT\x02\x00\x00\x00\x00\x00\x00\x00", [2]int64{n, 0})},
		{"reserved bytes not zero", "header", meta("extents/1", n), extents("CTXEXTNT\x01\x00\x00\x00\x01\x00\x00\x00", [2]int64{n, 0})},
		{"a plain core", "header", meta("extents/1", n), append([]byte("\x7fELF"), make([]byte, 60)...)},
		{"another format in meta.json", "format", meta("raw", n), ok},
		{"no format in meta.json", "format", meta("", n), ok},
		{"offsets out of order", "order", meta("extents/1", n), extents(goodHeader, [2]int64{4096, 10}, [2]int64{0, 10}, [2]int64{n, 0})},
		{"two extents overlap", "order", meta("extents/1", n), extents(goodHeader, [2]int64{0, 100}, [2]int64{50, 10}, [2]int64{n, 0})},
		{"an extent past the length", "past", meta("extents/1", n), extents(goodHeader, [2]int64{n - 5, 10}, [2]int64{n, 0})},
		{"a length that differs from meta.json", "length", meta("extents/1", n), extents(goodHeader, [2]int64{0, 10}, [2]int64{n + 4096, 0})},
		{"a length over 1 TiB", "1 TiB", meta("extents/1", 2<<40), extents(goodHeader, [2]int64{0, 10}, [2]int64{2 << 40, 0})},
		{"data over live.maxCoreSize", "live.maxCoreSize", meta("extents/1", n), extents(goodHeader, [2]int64{0, 3000}, [2]int64{8192, 3000}, [2]int64{n, 0})},
		{"too many extents", "extents", meta("extents/1", n), extents(goodHeader, [2]int64{0, 1}, [2]int64{10, 1}, [2]int64{20, 1}, [2]int64{30, 1}, [2]int64{n, 0})},
		{"an extent of length 0 before the end", "length 0", meta("extents/1", n), extents(goodHeader, [2]int64{0, 10}, [2]int64{100, 0}, [2]int64{200, 10}, [2]int64{n, 0})},
		{"bytes after the end record", "after the end", meta("extents/1", n), append(slices.Clone(ok), 'z')},
		{"a short read in the data", "short", meta("extents/1", n), ok[:16+16+5]},
		{"a short read in the header", "short", meta("extents/1", n), ok[:10]},
		{"no end record", "short", meta("extents/1", n), ok[:16+16+10]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := liveCacheID(time.Now().Unix())
			srv := httptest.NewServer(objectS3{
				"live/" + id + "/meta.json": tc.meta,
				"live/" + id + "/core":      tc.core,
				"live/" + id + "/binary":    []byte("ELF"),
			})
			defer srv.Close()
			c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
				Creds: credentials.NewStaticV4("k", "s", ""), Region: "us-east-1"})
			if err != nil {
				t.Fatal(err)
			}
			cache := t.TempDir()
			h := &handlers{cache: cache, store: S3Store{Client: c, Bucket: "corectx", MaxCoreData: 4096, MaxExtents: 3}}
			dir, err := h.fetch(t.Context(), id)
			left, _ := os.ReadDir(cache)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				got, _ := os.ReadFile(filepath.Join(dir, "core"))
				want := make([]byte, n)
				copy(want, "xxxxxxxxxx")
				copy(want[4096:], strings.Repeat("x", 20))
				if !bytes.Equal(got, want) {
					t.Errorf("the core after fetch differs: %d bytes", len(got))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v; want an error that says %q", err, tc.want)
			}
			if len(left) != 0 {
				t.Errorf("the cache holds %v; want nothing", left)
			}
		})
	}
}

// TestFetchLiveFilesLimit: the files of a live result other than core count toward
// live.maxCoreSize, and a refused fetch leaves no file in the cache (issue #99).
// A crash result has no such limit.
func TestFetchLiveFilesLimit(t *testing.T) {
	const n = 1 << 20
	meta, _ := json.Marshal(map[string]any{"kind": "core", "coreFormat": "extents/1", "coreLength": n})
	core := extents(goodHeader, [2]int64{0, 10}, [2]int64{n, 0})
	big := bytes.Repeat([]byte("y"), 5000)
	liveID := liveCacheID(time.Now().Unix())
	const crash = "1796653023-10255"
	for _, tc := range []struct {
		name, id, want string
		objects        objectS3
		sizes          map[string]int
	}{
		{"a live result with small files", liveID, "", objectS3{
			"live/" + liveID + "/meta.json": meta, "live/" + liveID + "/core": core,
			"live/" + liveID + "/binary": []byte("ELF"), "live/" + liveID + "/root/lib.so": []byte("lib"),
		}, nil},
		{"a live result with a big file", liveID, "live.maxCoreSize", objectS3{
			"live/" + liveID + "/meta.json": meta, "live/" + liveID + "/core": core,
			"live/" + liveID + "/binary": []byte("ELF"), "live/" + liveID + "/root/big": big,
		}, nil},
		{"two files under the limit with a sum over it", liveID, "live.maxCoreSize", objectS3{
			"live/" + liveID + "/meta.json": meta, "live/" + liveID + "/core": core,
			"live/" + liveID + "/root/a": big[:3000], "live/" + liveID + "/root/b": big[:3000],
		}, nil},
		{"a listing over the limit", liveID, "live.maxCoreSize", objectS3{
			"live/" + liveID + "/meta.json": meta, "live/" + liveID + "/core": core,
			"live/" + liveID + "/binary": []byte("ELF"), "live/" + liveID + "/root/big": []byte("y"),
		}, map[string]int{"live/" + liveID + "/root/big": 5000}},
		{"a file larger than its listing", liveID, "live.maxCoreSize", objectS3{
			"live/" + liveID + "/meta.json": meta, "live/" + liveID + "/core": core,
			"live/" + liveID + "/binary": []byte("ELF"), "live/" + liveID + "/root/big": big,
		}, map[string]int{"live/" + liveID + "/root/big": 10}},
		{"a crash result with a big file", crash, "", objectS3{
			crash + "/core": []byte("CORE"), crash + "/binary": big,
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(sizedS3{tc.objects, tc.sizes})
			defer srv.Close()
			c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
				Creds: credentials.NewStaticV4("k", "s", ""), Region: "us-east-1"})
			if err != nil {
				t.Fatal(err)
			}
			cache := t.TempDir()
			h := &handlers{cache: cache, store: S3Store{Client: c, Bucket: "corectx", MaxCoreData: 4096}}
			dir, err := h.fetch(t.Context(), tc.id)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				for k, b := range tc.objects {
					rel := strings.TrimPrefix(strings.TrimPrefix(k, "live/"), tc.id+"/")
					if rel == "core" && tc.id == liveID {
						continue
					}
					if got, _ := os.ReadFile(filepath.Join(dir, rel)); !bytes.Equal(got, b) {
						t.Errorf("%s after fetch: %d bytes; want %d", rel, len(got), len(b))
					}
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v; want an error that says %q", err, tc.want)
			}
			if left, _ := os.ReadDir(cache); len(left) != 0 {
				t.Errorf("the cache holds %v; want nothing", left)
			}
		})
	}
}
