package mcpserver

import (
	"context"
	"errors"
	"io"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// maxMetaBytes bounds the read of one meta.json.
const maxMetaBytes = 4 << 20

// RecordOptions are the flags of corectx baseline record.
type RecordOptions struct {
	Namespace, Name, Replaces string
	From                      []string
	DryRun                    bool
}

// SourceReader opens one file of a crash in S3.
type SourceReader interface {
	Open(ctx context.Context, id, name string) (io.ReadCloser, error)
}

// Record builds a proposed baseline from crashes, prints it, and creates it.
func Record(ctx context.Context, o RecordOptions, src SourceReader, kube kubernetes.Interface, dyn dynamic.Interface, out io.Writer) error {
	return errors.New("not built")
}
