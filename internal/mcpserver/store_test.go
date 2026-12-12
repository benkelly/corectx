package mcpserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var credential = regexp.MustCompile(`Credential=([^/]+)/`)

// keyLog records the access key and the bucket of each request.
type keyLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *keyLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := credential.FindStringSubmatch(r.Header.Get("Authorization"))
	bucket, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	l.mu.Lock()
	l.seen = append(l.seen, key[1]+" "+bucket)
	l.mu.Unlock()
	if r.URL.Query().Has("list-type") {
		fmt.Fprintf(w, `<ListBucketResult><Name>%s</Name><IsTruncated>false</IsTruncated></ListBucketResult>`, bucket)
		return
	}
	w.Header().Set("Last-Modified", "Mon, 07 Dec 2026 14:17:03 GMT")
	if strings.HasSuffix(r.URL.Path, "/meta.json") {
		w.Write([]byte(`{"kind":"core","coreFormat":"extents/1","coreLength":1}`))
		return
	}
	w.Write([]byte("x"))
}

func (l *keyLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.seen
	l.seen = nil
	return s
}

// TestS3StoreLiveBucket: with a live bucket (decision 1 of L3), the MCP server reads
// live/ there with the read key, and every crash with the crash key.
func TestS3StoreLiveBucket(t *testing.T) {
	log := &keyLog{}
	srv := httptest.NewServer(log)
	defer srv.Close()
	client := func(key string) *minio.Client {
		c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
			Creds: credentials.NewStaticV4(key, "s", ""), Region: "us-east-1"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	s := S3Store{Client: client("crash"), Bucket: "corectx", Live: client("read"), LiveBucket: "corectx-live"}
	for _, tc := range []struct {
		what string
		do   func() error
		want string
	}{
		{"list crashes", func() error { _, err := s.IDs(t.Context()); return err }, "crash corectx"},
		{"read a crash card", func() error { _, err := s.Get(t.Context(), "1796653023-10255", "card.md"); return err }, "crash corectx"},
		{"list live results", func() error { _, err := s.LiveIDs(t.Context()); return err }, "read corectx-live"},
		{"read a live card", func() error {
			_, err := s.Get(t.Context(), "live/1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8", "card.md")
			return err
		}, "read corectx-live"},
		{"fetch a live core", func() error {
			return s.Fetch(t.Context(), "live/1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8", t.TempDir())
		}, "read corectx-live"},
	} {
		if err := tc.do(); err != nil {
			t.Errorf("%s: %v", tc.what, err)
		}
		for _, got := range log.take() {
			if got != tc.want {
				t.Errorf("%s: a request with %q, want %q", tc.what, got, tc.want)
			}
		}
	}
	// With no live bucket, live/ stays in the crash bucket, with the crash key.
	s = S3Store{Client: client("crash"), Bucket: "corectx"}
	s.LiveIDs(t.Context())
	s.Get(t.Context(), "live/x", "card.md")
	for _, got := range log.take() {
		if got != "crash corectx" {
			t.Errorf("no live bucket: a request with %q, want \"crash corectx\"", got)
		}
	}
}
