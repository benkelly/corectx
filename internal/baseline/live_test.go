package baseline

import (
	"context"
	"io"
	"strings"
	"testing"
)

// noReads fails the test at each read.
type noReads struct{ t *testing.T }

func (n noReads) Open(_ context.Context, id, name string) (io.ReadCloser, error) {
	n.t.Errorf("read %s/%s", id, name)
	return io.NopCloser(strings.NewReader("{}")), nil
}

// TestReadLiveChecksID: ReadLive refuses a bad live ID before any read of the store.
func TestReadLiveChecksID(t *testing.T) {
	const id = "1796731140-0c09f38d-c8b7-4181-a171-d6c586e4bae8"
	for _, bad := range []string{"1796731140-0c09f38d", "1796653001-101-node-a", "../" + id, id + "/../x", ""} {
		if _, err := ReadLive(context.Background(), noReads{t}, bad); err == nil || !strings.Contains(err.Error(), "bad live ID") {
			t.Errorf("ReadLive(%q): err = %v, want bad live ID", bad, err)
		}
	}
}
