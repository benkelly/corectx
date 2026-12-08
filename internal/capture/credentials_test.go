package capture

import (
	"path/filepath"
	"testing"
)

func TestS3CredentialChain(t *testing.T) {
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAFROMAWSENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")

	t.Setenv("S3_ACCESS_KEY", "")
	t.Setenv("S3_SECRET_KEY", "")
	v, err := S3Credentials().Get()
	if err != nil || v.AccessKeyID != "AKIAFROMAWSENV" {
		t.Errorf("no S3_* keys: got %q, %v; want the AWS_ACCESS_KEY_ID value", v.AccessKeyID, err)
	}

	t.Setenv("S3_ACCESS_KEY", "s3-key")
	t.Setenv("S3_SECRET_KEY", "s3-secret")
	v, err = S3Credentials().Get()
	if err != nil || v.AccessKeyID != "s3-key" {
		t.Errorf("with S3_* keys: got %q, %v; want the S3_ACCESS_KEY value first", v.AccessKeyID, err)
	}
}
