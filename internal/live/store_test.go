//go:build store

// TestLiveBucketKeys applies deploy/live-bucket-policy.json to a real S3 store and checks
// the rights of the three keys of the live bucket (L3 criteria 18 and 20), and of the
// node agent's key (criterion 12). make e2e-kind runs it against the demo store, with the
// users that it creates.
package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/signer"
)

const (
	liveBucket  = "corectx-live"
	crashBucket = "corectx" // the bucket of crash cores, which no live key can use
)

type storeKey struct{ id, secret string }

func (k storeKey) client(t *testing.T) *minio.Client {
	c, err := minio.New(os.Getenv("CORECTX_TEST_S3"), &minio.Options{Creds: credentials.NewStaticV4(k.id, k.secret, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// get sends a signed GET, for GetPart, which minio-go does not have. It returns the status.
func (k storeKey) get(t *testing.T, path string) int {
	req, _ := http.NewRequest(http.MethodGet, "http://"+os.Getenv("CORECTX_TEST_S3")+path, nil)
	req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	req = signer.SignV4(*req, k.id, k.secret, "", "us-east-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func readAll(c *minio.Client, key string) error { return readFrom(c, liveBucket, key) }

func readFrom(c *minio.Client, bucket, key string) error {
	o, err := c.GetObject(context.Background(), bucket, key, minio.GetObjectOptions{})
	if err == nil {
		_, err = io.ReadAll(o)
	}
	return err
}

func list(c *minio.Client, prefix string) error { return listIn(c, liveBucket, prefix) }

func listIn(c *minio.Client, bucket, prefix string) error {
	for o := range c.ListObjects(context.Background(), bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return o.Err
		}
	}
	return nil
}

func put(c *minio.Client, key string, size int) error { return putIn(c, liveBucket, key, size) }

func putIn(c *minio.Client, bucket, key string, size int) error {
	_, err := c.PutObject(context.Background(), bucket, key, bytes.NewReader(make([]byte, size)), int64(size), minio.PutObjectOptions{})
	return err
}

func TestLiveBucketKeys(t *testing.T) {
	if os.Getenv("CORECTX_TEST_S3") == "" {
		t.Skip("set CORECTX_TEST_S3 and the keys; make e2e-kind does")
	}
	key := func(name string) storeKey {
		return storeKey{os.Getenv("CORECTX_TEST_" + name + "_KEY"), os.Getenv("CORECTX_TEST_" + name + "_SECRET")}
	}
	root, job, mcp, ctl, agent := key("ROOT"), key("JOB"), key("MCP"), key("CONTROLLER"), key("AGENT")
	policy, err := os.ReadFile("../../deploy/live-bucket-policy.json")
	if err != nil {
		t.Fatal(err)
	}
	p := strings.NewReplacer("${BUCKET}", liveBucket, "${JOB_KEY}", job.id, "${MCP_KEY}", mcp.id, "${CONTROLLER_KEY}", ctl.id).Replace(string(policy))
	ctx := context.Background()
	rc := root.client(t)
	for _, b := range []string{liveBucket, crashBucket} {
		if ok, err := rc.BucketExists(ctx, b); err != nil {
			t.Fatal(err)
		} else if !ok {
			if err := rc.MakeBucket(ctx, b, minio.MakeBucketOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A crash card, and a file of the live bucket outside live/, with the root key.
	if err := putIn(rc, crashBucket, "1796653023-10255/card.md", 1); err != nil {
		t.Fatal(err)
	}
	if err := put(rc, "notes/x", 1); err != nil {
		t.Fatal(err)
	}
	if err := rc.SetBucketPolicy(ctx, liveBucket, p); err != nil {
		t.Fatalf("the policy: %v", err)
	}

	id := "live/1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8/"
	jc, mc, cc, ac := job.client(t), mcp.client(t), ctl.client(t), agent.client(t)
	// An unfinished upload of the job key, for the checks of the read and delete keys.
	jcore := minio.Core{Client: jc}
	upload, err := jcore.NewMultipartUpload(ctx, liveBucket, id+"open", minio.PutObjectOptions{})
	if err == nil {
		_, err = jcore.PutObjectPart(ctx, liveBucket, id+"open", upload, 1, bytes.NewReader(make([]byte, 5<<20)), 5<<20, minio.PutObjectPartOptions{})
	}
	if err != nil {
		t.Fatalf("the job key starts an upload: %v", err)
	}
	listUploads := func(c *minio.Client) error {
		_, err := minio.Core{Client: c}.ListMultipartUploads(ctx, liveBucket, "live/", "", "", "", 10)
		return err
	}
	listParts := func(c *minio.Client) error {
		_, err := minio.Core{Client: c}.ListObjectParts(ctx, liveBucket, id+"open", upload, 0, 10)
		return err
	}
	location := func(k storeKey) error {
		if s := k.get(t, "/"+liveBucket+"?location"); s != http.StatusOK {
			return errors.New(http.StatusText(s))
		}
		return nil
	}
	getPart := func(k storeKey) error {
		// The request form on the GetPart page of the S3 API reference:
		//   GET /{Key+}?part&partNumber={PartNumber}&uploadId={UploadId} HTTP/1.1
		// The demo store has no GetPart, and answers this form with the list of parts.
		if s := k.get(t, "/"+liveBucket+"/"+id+"open?part&partNumber=1&uploadId="+upload); s != http.StatusOK {
			return errors.New(http.StatusText(s))
		}
		return nil
	}

	for _, tc := range []struct {
		what  string
		allow bool
		do    func() error
	}{
		// Criterion 18: the write key uploads a core in parts, and cannot read or list.
		{"write key: a core of 20 MiB, in parts", true, func() error { return put(jc, id+"core", 20<<20) }},
		{"write key: a file outside live/", false, func() error { return put(jc, "crash/x", 1) }},
		{"write key: read a core", false, func() error { return readAll(jc, id+"core") }},
		{"write key: list live/", false, func() error { return list(jc, "live/") }},
		{"write key: list unfinished uploads", false, func() error { return listUploads(jc) }},
		{"write key: stop its own unfinished upload", true, func() error {
			own, err := jcore.NewMultipartUpload(ctx, liveBucket, id+"own", minio.PutObjectOptions{})
			if err == nil {
				err = jcore.AbortMultipartUpload(ctx, liveBucket, id+"own", own)
			}
			return err
		}},
		// Criterion 12: the node agent's key uses the crash bucket, and not the live bucket.
		{"agent key: write a crash card", true, func() error { return putIn(ac, crashBucket, "1796653024-10256/card.md", 1) }},
		{"agent key: read a crash card", true, func() error { return readFrom(ac, crashBucket, "1796653023-10255/card.md") }},
		{"agent key: list the crash bucket", true, func() error { return listIn(ac, crashBucket, "") }},
		{"agent key: read a core", false, func() error { return readAll(ac, id+"core") }},
		{"agent key: list live/", false, func() error { return list(ac, "live/") }},
		{"agent key: write a file", false, func() error { return put(ac, id+"x", 1) }},
		// Criterion 20: the read key cannot read or find an unfinished upload.
		{"read key: read a core", true, func() error { return readAll(mc, id+"core") }},
		{"read key: list live/", true, func() error { return list(mc, "live/") }},
		{"read key: write a file", false, func() error { return put(mc, id+"x", 1) }},
		{"read key: delete a core", false, func() error { return mc.RemoveObject(ctx, liveBucket, id+"core", minio.RemoveObjectOptions{}) }},
		{"read key: list unfinished uploads", false, func() error { return listUploads(mc) }},
		{"read key: list the parts of an unfinished upload", false, func() error { return listParts(mc) }},
		{"read key: GetPart of an unfinished upload", false, func() error { return getPart(mcp) }},
		// The delete key of the controller.
		{"delete key: read a core", false, func() error { return readAll(cc, id+"core") }},
		{"delete key: write a file", false, func() error { return put(cc, id+"x", 1) }},
		{"delete key: list live/", true, func() error { return list(cc, "live/") }},
		{"delete key: list unfinished uploads", true, func() error { return listUploads(cc) }},
		{"delete key: stop an unfinished upload", true, func() error {
			return minio.Core{Client: cc}.AbortMultipartUpload(ctx, liveBucket, id+"open", upload)
		}},
		{"delete key: delete a core", true, func() error { return cc.RemoveObject(ctx, liveBucket, id+"core", minio.RemoveObjectOptions{}) }},
		// minio-go asks for the region of a bucket with GetBucketLocation, when the client
		// has no region. On AWS S3, a denied answer can send the requests to the wrong region.
		{"write key: get the bucket location", true, func() error { return location(job) }},
		{"read key: get the bucket location", true, func() error { return location(mcp) }},
		{"delete key: get the bucket location", true, func() error { return location(ctl) }},
		// Outside live/ in the live bucket.
		{"read key: read a file outside live/", false, func() error { return readAll(mc, "notes/x") }},
		{"read key: list the bucket root", false, func() error { return list(mc, "") }},
		{"delete key: delete a file outside live/", false, func() error {
			cc.RemoveObject(ctx, liveBucket, "notes/x", minio.RemoveObjectOptions{})
			_, err := rc.StatObject(ctx, liveBucket, "notes/x", minio.StatObjectOptions{})
			if err == nil {
				return errors.New("the file is still there")
			}
			return nil
		}},
		// The crash bucket: decision 1 keeps every live key out of it.
		{"write key: read a crash card", false, func() error { return readFrom(jc, crashBucket, "1796653023-10255/card.md") }},
		{"write key: list the crash bucket", false, func() error { return listIn(jc, crashBucket, "") }},
		{"write key: write to the crash bucket", false, func() error { return putIn(jc, crashBucket, "x", 1) }},
		{"read key: read a crash card", false, func() error { return readFrom(mc, crashBucket, "1796653023-10255/card.md") }},
		{"read key: list the crash bucket", false, func() error { return listIn(mc, crashBucket, "") }},
		{"delete key: read a crash card", false, func() error { return readFrom(cc, crashBucket, "1796653023-10255/card.md") }},
		{"delete key: list the crash bucket", false, func() error { return listIn(cc, crashBucket, "") }},
	} {
		err := tc.do()
		if (err == nil) != tc.allow {
			t.Errorf("%s: allowed %t, want %t (%v)", tc.what, err == nil, tc.allow, err)
			continue
		}
		t.Logf("ok  %s: allowed %t", tc.what, tc.allow)
	}
}

// TestS3LivePrune: the controller deletes an old result and stops an old unfinished
// upload with the delete key (L3 criteria 13 and 16). It runs after TestLiveBucketKeys,
// which applies the policy. The store sets the start time of an upload, so the clock of
// the controller runs two days ahead, and the recent result has an ID from that future.
func TestS3LivePrune(t *testing.T) {
	if os.Getenv("CORECTX_TEST_S3") == "" {
		t.Skip("set CORECTX_TEST_S3 and the keys; make e2e-kind does")
	}
	key := func(name string) storeKey {
		return storeKey{os.Getenv("CORECTX_TEST_" + name + "_KEY"), os.Getenv("CORECTX_TEST_" + name + "_SECRET")}
	}
	ctx := context.Background()
	rc, jc := key("ROOT").client(t), key("JOB").client(t)
	clock := time.Now().Add(48 * time.Hour)
	uid := "-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	old, recent := "1700000000"+uid, fmt.Sprintf("%d%s", clock.Add(-time.Hour).Unix(), uid)
	for _, id := range []string{old, recent} {
		if err := put(jc, "live/"+id+"/card.md", 1); err != nil {
			t.Fatal(err)
		}
	}
	upload, err := minio.Core{Client: jc}.NewMultipartUpload(ctx, liveBucket, "live/"+old+"/core", minio.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := &Controller{KeepCores: 24 * time.Hour, Live: S3Live{Client: key("CONTROLLER").client(t), Bucket: liveBucket},
		Now: func() time.Time { return clock }}
	if err := c.PruneLive(ctx); err != nil {
		t.Fatalf("PruneLive with the delete key: %v", err)
	}
	if _, err := rc.StatObject(ctx, liveBucket, "live/"+old+"/card.md", minio.StatObjectOptions{}); err == nil {
		t.Error("the old result is still there")
	}
	if _, err := rc.StatObject(ctx, liveBucket, "live/"+recent+"/card.md", minio.StatObjectOptions{}); err != nil {
		t.Errorf("the recent result is gone: %v", err)
	}
	ups, err := minio.Core{Client: rc}.ListMultipartUploads(ctx, liveBucket, "live/", "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range ups.Uploads {
		if u.UploadID == upload {
			t.Error("the old unfinished upload is still there")
		}
	}
	t.Logf("ok  delete key: an old result deleted, a recent one kept, an old upload stopped")
}
