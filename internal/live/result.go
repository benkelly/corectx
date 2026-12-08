package live

import (
	"context"
	"regexp"

	"k8s.io/client-go/kubernetes"
)

// IDPattern matches a live result ID: the creation time of the request in Unix seconds,
// then its UID. Results are in live/<id>/ in S3.
var IDPattern = regexp.MustCompile(`^[0-9]{10}-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ResultID returns the live result ID of a request.
func ResultID(r *Request) string {
	return ""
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
	return nil
}

// WhoAmI returns the user name of the client, as the API server sees it.
func WhoAmI(ctx context.Context, kube kubernetes.Interface) (string, error) {
	return "", nil
}
