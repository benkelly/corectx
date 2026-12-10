package live

import (
	"encoding/json"
	"strings"
	"testing"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestPingResult(t *testing.T) {
	m := ResultMeta{Time: "2026-12-08T12:00:00Z", Namespace: "shop", Pod: "web-0", Request: "ping-abc", Kind: "ping", Node: "n1"}
	files := PingResult(m, 46)
	card := string(files["card.md"])
	for _, want := range []string{"PING", "node n1", "shop/web-0", "46 processes"} {
		if !strings.Contains(card, want) {
			t.Errorf("card.md does not contain %q:\n%s", want, card)
		}
	}
	var got ResultMeta
	if err := json.Unmarshal(files["meta.json"], &got); err != nil || got.Kind != "ping" || got.Node != "n1" ||
		got.Pod != "web-0" || got.Summary != "node n1, 46 processes" {
		t.Errorf("meta.json: %s, %v", files["meta.json"], err)
	}
}

// TestControllerResultID: the Job gets the result ID and the S3 settings, and the status
// names the result ID when the Job starts.
func TestControllerResultID(t *testing.T) {
	uid := func(r *Request) { r.UID = "0c09f38d-c8b7-4181-a171-d6c586e4bae8" }
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping", uid))
	e.c.S3 = S3Config{Endpoint: "s3.example:9000", Bucket: "crashes", Secure: "true", Secret: "corectx-s3"}
	e.reconcile(t)
	r := e.get(t, "r1")
	id := ResultID(&r)
	if id != "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8" || !IDPattern.MatchString(id) {
		t.Errorf("ResultID = %q, want <unix time>-<uid>", id)
	}
	if r.Status.ResultID != id {
		t.Errorf("status.resultID = %q, want %q", r.Status.ResultID, id)
	}
	jobs := e.jobs(t)
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	j := jobs[0]
	env := map[string]corev1.EnvVar{}
	for _, v := range j.Spec.Template.Spec.Containers[0].Env {
		env[v.Name] = v
	}
	for name, value := range map[string]string{"CORECTX_LIVE_ID": id, "CORECTX_LIVE_NAMESPACE": "shop", "CORECTX_LIVE_POD": "web-0",
		"CORECTX_LIVE_REQUEST": "r1", "S3_ENDPOINT": "s3.example:9000", "S3_BUCKET": "crashes", "S3_SECURE": "true"} {
		if env[name].Value != value {
			t.Errorf("Job env %s = %q, want %q", name, env[name].Value, value)
		}
	}
	wantKeys(t, env, "corectx-s3", "access-key", "secret-key")
}

func wantKeys(t *testing.T, env map[string]corev1.EnvVar, secret, access, key string) {
	t.Helper()
	for name, k := range map[string]string{"S3_ACCESS_KEY": access, "S3_SECRET_KEY": key} {
		if v := env[name].ValueFrom; v == nil || v.SecretKeyRef == nil || v.SecretKeyRef.Name != secret || v.SecretKeyRef.Key != k {
			t.Errorf("Job env %s: want the key %s of the Secret %s, got %+v", name, k, secret, env[name])
		}
	}
}

// TestControllerLiveBucketKeys: with a live bucket (decision 1 of L3), a Job writes to it
// with the write key of its Secret.
func TestControllerLiveBucketKeys(t *testing.T) {
	e := newEnv(t, withPolicy(pod("web-0", "n1", "u1", true)), req("r1", "web-0", "ping"))
	e.c.S3 = S3Config{Endpoint: "s3.example:9000", Bucket: "corectx-live", Secure: "true", Secret: "corectx-live-keys", KeyPrefix: "write-"}
	e.reconcile(t)
	jobs := e.jobs(t)
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	env := map[string]corev1.EnvVar{}
	for _, v := range jobs[0].Spec.Template.Spec.Containers[0].Env {
		env[v.Name] = v
	}
	if env["S3_BUCKET"].Value != "corectx-live" {
		t.Errorf("Job env S3_BUCKET = %q, want corectx-live", env["S3_BUCKET"].Value)
	}
	wantKeys(t, env, "corectx-live-keys", "write-access-key", "write-secret-key")
}

func TestWhoAmI(t *testing.T) {
	kube := kubefake.NewClientset()
	kube.PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectReview{Status: authv1.SelfSubjectReviewStatus{
			UserInfo: authv1.UserInfo{Username: "alice@example.com"}}}, nil
	})
	if got, err := WhoAmI(t.Context(), kube); err != nil || got != "alice@example.com" {
		t.Errorf("WhoAmI = %q, %v; want alice@example.com", got, err)
	}
}

// TestUploadChecksID: the ID becomes part of an S3 key, so a bad one fails before the
// client is used.
func TestUploadChecksID(t *testing.T) {
	for _, id := range []string{"", "../x", "1796731140-../../crashes", "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8/../x"} {
		if err := Upload(t.Context(), nil, "corectx", id, nil); err == nil || !strings.Contains(err.Error(), "bad live ID") {
			t.Errorf("Upload with ID %q: %v, want bad live ID", id, err)
		}
	}
}
