package live

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// LiveUpload is an unfinished multipart upload in the live bucket.
type LiveUpload struct {
	Key, ID string
	Started time.Time
}

// LiveStore lists and deletes the results in the live bucket, with its delete key.
type LiveStore interface {
	Results(ctx context.Context) ([]string, error) // the IDs of live/<id>/
	DeleteResult(ctx context.Context, id string) error
	Uploads(ctx context.Context) ([]LiveUpload, error) // the unfinished uploads under live/
	Abort(ctx context.Context, u LiveUpload) error
}

// PruneLive deletes each result whose request is older than KeepCores, by the creation
// time in its ID, and stops each unfinished upload under live/ that started before then.
func (c *Controller) PruneLive(ctx context.Context) error {
	cut := c.Now().Add(-c.KeepCores)
	ids, err := c.Live.Results(ctx)
	errs := []error{err}
	for _, id := range ids {
		if !IDPattern.MatchString(id) {
			continue
		}
		created, _ := strconv.ParseInt(id[:10], 10, 64)
		if !time.Unix(created, 0).After(cut) {
			errs = append(errs, c.Live.DeleteResult(ctx, id))
		}
	}
	ups, err := c.Live.Uploads(ctx)
	errs = append(errs, err)
	for _, u := range ups {
		if strings.HasPrefix(u.Key, "live/") && u.Started.Before(cut) {
			errs = append(errs, c.Live.Abort(ctx, u))
		}
	}
	return errors.Join(errs...)
}

// pruneEvery is the time between two prunes: half of keepCores, from one minute to one
// hour.
func pruneEvery(keepCores time.Duration) time.Duration {
	return max(min(keepCores/2, time.Hour), time.Minute)
}

// CheckKeepCores refuses a live.keepCores below the core Job deadline plus the one-minute
// lower bound of pruneEvery. A shorter value can stop an upload that is still in progress.
func CheckKeepCores(keep time.Duration) error {
	floor := time.Duration(deadline(Spec{Kind: "core"}))*time.Second + time.Minute
	if keep < floor {
		return fmt.Errorf("live.keepCores %s is shorter than the core Job deadline plus one minute (%s)", keep, floor)
	}
	return nil
}

func (c *Controller) pruneLoop(ctx context.Context) {
	for {
		if err := c.PruneLive(ctx); err != nil && ctx.Err() == nil {
			slog.Error("live controller: delete old live results", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pruneEvery(c.KeepCores)):
		}
	}
}

// S3Live is the live bucket, with the delete key of the controller.
type S3Live struct {
	Client *minio.Client
	Bucket string
}

func (s S3Live) Results(ctx context.Context) ([]string, error) {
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

func (s S3Live) DeleteResult(ctx context.Context, id string) error {
	if !IDPattern.MatchString(id) {
		return fmt.Errorf("bad live ID %q", id)
	}
	for o := range s.Client.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{Prefix: "live/" + id + "/", Recursive: true}) {
		if o.Err != nil {
			return o.Err
		}
		if err := s.Client.RemoveObject(ctx, s.Bucket, o.Key, minio.RemoveObjectOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func (s S3Live) Uploads(ctx context.Context) ([]LiveUpload, error) {
	core := minio.Core{Client: s.Client}
	var ups []LiveUpload
	key, id := "", ""
	for {
		r, err := core.ListMultipartUploads(ctx, s.Bucket, "live/", key, id, "", 1000)
		if err != nil {
			return nil, err
		}
		for _, u := range r.Uploads {
			ups = append(ups, LiveUpload{Key: u.Key, ID: u.UploadID, Started: u.Initiated})
		}
		if !r.IsTruncated {
			return ups, nil
		}
		key, id = r.NextKeyMarker, r.NextUploadIDMarker
	}
}

func (s S3Live) Abort(ctx context.Context, u LiveUpload) error {
	return minio.Core{Client: s.Client}.AbortMultipartUpload(ctx, s.Bucket, u.Key, u.ID)
}
