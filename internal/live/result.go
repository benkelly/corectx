package live

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// IDPattern matches a live result ID: the creation time of the request in Unix seconds,
// then its UID. Results are in live/<id>/ in S3.
var IDPattern = regexp.MustCompile(`^[0-9]{10}-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IDCreated returns the creation time in a live ID. A bad ID is not a time.
func IDCreated(id string) (time.Time, bool) {
	if !IDPattern.MatchString(id) {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(id[:10], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// ResultID returns the live result ID of a request.
func ResultID(r *Request) string {
	return fmt.Sprintf("%d-%s", r.CreationTimestamp.Unix(), r.UID)
}

// ResultMeta describes one live result, in meta.json.
type ResultMeta struct {
	Time      string `json:"time"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Request   string `json:"request"`
	Kind      string `json:"kind"`
	Node      string `json:"node"`
	Summary   string `json:"summary"`
}

// PingResult returns the files of a ping result: card.md and meta.json.
func PingResult(m ResultMeta, processes int) map[string][]byte {
	m.Summary = fmt.Sprintf("node %s, %d processes", m.Node, processes)
	card := fmt.Sprintf("PING  %s\nWHEN  %s\nPOD   %s/%s\nREQUEST %s\n", m.Summary, m.Time, m.Namespace, m.Pod, m.Request)
	meta, _ := json.Marshal(m)
	return map[string][]byte{"card.md": []byte(card), "meta.json": meta}
}

// Upload writes the files of a result to live/<id>/ in the bucket. It creates the bucket
// only when the store says that it is missing: a write-only key cannot ask.
func Upload(ctx context.Context, c *minio.Client, bucket, id string, files map[string][]byte) error {
	if !IDPattern.MatchString(id) {
		return fmt.Errorf("bad live ID %q", id)
	}
	made := false
	for name, b := range files {
		put := func() error {
			_, err := c.PutObject(ctx, bucket, "live/"+id+"/"+name, bytes.NewReader(b), int64(len(b)), minio.PutObjectOptions{})
			return err
		}
		err := put()
		if !made && minio.ToErrorResponse(err).Code == minio.NoSuchBucket {
			if err = c.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
				return fmt.Errorf("bucket %s: %w", bucket, err)
			}
			made, err = true, put()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// UploadFile streams one file, such as a core, to live/<id>/<name> in the bucket, in
// parts of 16 MiB. The bucket must exist.
func UploadFile(ctx context.Context, c *minio.Client, bucket, id, name, path string) error {
	if !IDPattern.MatchString(id) {
		return fmt.Errorf("bad live ID %q", id)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, bucket, "live/"+id+"/"+name, f, st.Size(), minio.PutObjectOptions{})
	return err
}

// WhoAmI returns the user name of the client, as the API server sees it.
func WhoAmI(ctx context.Context, kube kubernetes.Interface) (string, error) {
	r, err := kube.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("who am I: %w", err)
	}
	return r.Status.UserInfo.Username, nil
}
