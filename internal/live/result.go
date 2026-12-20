package live

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	"github.com/minio/minio-go/v7"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// IDPattern matches a live result ID: the creation time of the request in Unix seconds,
// then its UID. Results are in live/<id>/ in S3.
var IDPattern = regexp.MustCompile(`^[0-9]{10}-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// CrashIDPattern matches a crash ID: <unix time>-<pid>, then an optional node name (a DNS name).
var CrashIDPattern = regexp.MustCompile(`^[0-9]+-[0-9]+(-[a-z0-9][a-z0-9.-]*)?$`)

// NamespacePattern matches a Kubernetes namespace name.
var NamespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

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
	// A core result names the format of its core object, and the length of the file.
	CoreFormat string `json:"coreFormat,omitempty"`
	CoreLength int64  `json:"coreLength,omitempty"`
	// Build names the build of the executable, or says why there is no build.
	Build *analyse.Build `json:"build,omitempty"`
	// The owner workload, the container, and its image digest, for a baseline.
	Owner     *analyse.Owner `json:"owner,omitempty"`
	Container string         `json:"container,omitempty"`
	ImageID   string         `json:"imageID,omitempty"`
	// A stacks or core result lists the executable mappings with their build IDs, and
	// counts executable memory, with the JSON names of a crash.
	Mapped       []analyse.Mapped    `json:"mapped,omitempty"`
	ExecMemory   *analyse.ExecMemory `json:"exec_memory,omitempty"`
	Names        *analyse.ProcNames  `json:"names,omitempty"`
	HotFunctions []string            `json:"hot_functions,omitempty"`
	ThreadRoles  []analyse.RoleCount `json:"thread_roles,omitempty"`
	Samples      int                 `json:"samples,omitempty"`
	MappedMore   int                 `json:"mapped_more,omitempty"` // executable mappings after the cut at analyse.MaxMapped
	Errors       []string            `json:"errors,omitempty"`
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

// UploadCoreDir uploads the folder of a core result to live/<id>/: core as an extent
// stream first, then each other regular file, such as binary and root/. Links do not go.
func UploadCoreDir(ctx context.Context, c *minio.Client, bucket, id, dir string) error {
	if err := UploadCore(ctx, c, bucket, id, filepath.Join(dir, "core")); err != nil {
		return err
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || path == filepath.Join(dir, "core") {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		_, err = c.FPutObject(ctx, bucket, "live/"+id+"/"+filepath.ToSlash(rel), path, minio.PutObjectOptions{})
		return err
	})
}

// UploadCore streams the extent stream of the core at path to live/<id>/core in the
// bucket, in parts of 16 MiB, so the Job holds one part in memory. The bucket must exist.
func UploadCore(ctx context.Context, c *minio.Client, bucket, id, path string) error {
	if !IDPattern.MatchString(id) {
		return fmt.Errorf("bad live ID %q", id)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(WriteExtents(path, pw)) }()
	_, err := c.PutObject(ctx, bucket, "live/"+id+"/core", pr, -1, minio.PutObjectOptions{PartSize: 16 << 20})
	pr.CloseWithError(err) // stops the writer when the upload fails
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
