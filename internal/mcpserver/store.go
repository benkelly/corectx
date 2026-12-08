package mcpserver

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
)

// Store reads crashes in the layout that the agent uploads: <id>/<file>.
type Store interface {
	IDs(ctx context.Context) ([]string, error)
	Get(ctx context.Context, id, name string) ([]byte, error)
	Fetch(ctx context.Context, id, dir string) error // copy every file of a crash to dir
	LiveIDs(ctx context.Context) ([]string, error)   // the folders in live/
}

type S3Store struct {
	Client *minio.Client
	Bucket string
}

func (s S3Store) IDs(ctx context.Context) ([]string, error) {
	var ids []string
	for o := range s.Client.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if id, ok := strings.CutSuffix(o.Key, "/"); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s S3Store) Get(ctx context.Context, id, name string) ([]byte, error) {
	o, err := s.Client.GetObject(ctx, s.Bucket, id+"/"+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	return io.ReadAll(o)
}

func (s S3Store) Fetch(ctx context.Context, id, dir string) error {
	for o := range s.Client.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{Prefix: id + "/", Recursive: true}) {
		if o.Err != nil {
			return o.Err
		}
		rel := strings.TrimPrefix(o.Key, id+"/")
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("object key %q leaves the crash folder", o.Key)
		}
		if err := s.Client.FGetObject(ctx, s.Bucket, o.Key, filepath.Join(dir, rel), minio.GetObjectOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func (s S3Store) LiveIDs(ctx context.Context) ([]string, error) {
	var ids []string
	for o := range s.Client.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{Prefix: "live/"}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if id, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "live/"), "/"); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
