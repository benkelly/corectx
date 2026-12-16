package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/benkelly/corectx/internal/live"
	"github.com/minio/minio-go/v7"
)

// Store reads crashes in the layout that the agent uploads: <id>/<file>.
type Store interface {
	IDs(ctx context.Context) ([]string, error)
	Get(ctx context.Context, id, name string) ([]byte, error)
	Open(ctx context.Context, id, name string) (io.ReadCloser, error) // the caller limits the read
	Fetch(ctx context.Context, id, dir string) error                  // copy every file of a crash to dir
	LiveIDs(ctx context.Context) ([]string, error)                    // the folders in live/
}

// S3Store reads crashes from Bucket. With Live set, it reads live/ from LiveBucket with
// that client: the read key of the live bucket (L3 decision 1).
type S3Store struct {
	Client     *minio.Client
	Bucket     string
	Live       *minio.Client
	LiveBucket string
	// MaxCoreData is live.maxCoreSize: the most data in a live core. 0 means 2 GiB.
	MaxCoreData int64
	MaxExtents  int // tests. 0 means live.MaxExtents
}

// at returns the client and the bucket for a crash ID or a live/<id> folder.
func (s S3Store) at(id string) (*minio.Client, string) {
	if s.Live != nil && strings.HasPrefix(id, "live/") {
		return s.Live, s.LiveBucket
	}
	return s.Client, s.Bucket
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
	c, bucket := s.at(id)
	o, err := c.GetObject(ctx, bucket, id+"/"+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	return io.ReadAll(o)
}

// Open reads one file of a crash. The caller limits the read.
func (s S3Store) Open(ctx context.Context, id, name string) (io.ReadCloser, error) {
	c, bucket := s.at(id)
	return c.GetObject(ctx, bucket, id+"/"+name, minio.GetObjectOptions{})
}

func (s S3Store) Fetch(ctx context.Context, id, dir string) error {
	c, bucket := s.at(id)
	var lim *live.ExtentLimits
	if strings.HasPrefix(id, "live/") {
		// A live core is an extent stream that a Job wrote, so meta.json sets its checks.
		raw, err := s.Get(ctx, id, "meta.json")
		if err != nil {
			return err
		}
		var m live.ResultMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("meta.json: %w", err)
		}
		if m.CoreFormat != live.CoreFormat {
			return fmt.Errorf("core format %q; this server reads %q", m.CoreFormat, live.CoreFormat)
		}
		lim = &live.ExtentLimits{Length: m.CoreLength, MaxData: cmp.Or(s.MaxCoreData, 2<<30), MaxExtents: cmp.Or(s.MaxExtents, live.MaxExtents)}
	}
	var used int64 // bytes of the live files other than core
	for o := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: id + "/", Recursive: true}) {
		if o.Err != nil {
			return o.Err
		}
		rel := strings.TrimPrefix(o.Key, id+"/")
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("object key %q leaves the crash folder", o.Key)
		}
		if lim != nil && rel == "core" {
			obj, err := c.GetObject(ctx, bucket, o.Key, minio.GetObjectOptions{})
			if err != nil {
				return err
			}
			err = live.ReadExtents(obj, filepath.Join(dir, rel), *lim)
			obj.Close()
			if err != nil {
				return fmt.Errorf("live core: %w", err)
			}
			continue
		}
		if lim == nil {
			if err := c.FGetObject(ctx, bucket, o.Key, filepath.Join(dir, rel), minio.GetObjectOptions{}); err != nil {
				return err
			}
			continue
		}
		// The other files of a live result share one more budget of live.maxCoreSize.
		if used+o.Size > lim.MaxData {
			return fmt.Errorf("the files of %s other than core are over live.maxCoreSize", id)
		}
		n, err := getAtMost(ctx, c, bucket, o.Key, filepath.Join(dir, rel), lim.MaxData-used)
		if err != nil {
			return err
		}
		used += n
	}
	return nil
}

// getAtMost copies an object to path, and fails with no file left when it holds more
// than limit bytes. It returns the number of bytes.
func getAtMost(ctx context.Context, c *minio.Client, bucket, key, path string, limit int64) (int64, error) {
	obj, err := c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return 0, err
	}
	defer obj.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(obj, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = fmt.Errorf("%s is over live.maxCoreSize", key)
	}
	if err != nil {
		os.Remove(path)
		return 0, err
	}
	return n, nil
}

func (s S3Store) LiveIDs(ctx context.Context) ([]string, error) {
	var ids []string
	c, bucket := s.at("live/")
	for o := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: "live/"}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if id, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "live/"), "/"); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
