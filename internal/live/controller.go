package live

import (
	"context"
	"log/slog"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Controller turns approved InspectRequest objects into Jobs, and writes their status.
type Controller struct {
	Kube              kubernetes.Interface
	Dyn               dynamic.Interface
	Namespace         string // where the Jobs run
	Image             string
	AutoApprove       []string
	RequestTTL        time.Duration
	KeepRequests      time.Duration
	MaxJobsPerNode    int
	MaxJobsPerCluster int
	Events            *slog.Logger
	Now               func() time.Time
}

// Reconcile acts once on every request. It returns the time until the next expiry or
// clean-up, or 0 if nothing waits.
func (c *Controller) Reconcile(ctx context.Context) (time.Duration, error) {
	return 0, nil
}

// Ping returns the node name and the number of processes in procDir.
func Ping(node, procDir string) (string, error) {
	return "", nil
}

// job returns the Job for one request on the node of pod.
func (c *Controller) job(r *Request, pod *corev1.Pod) *batchv1.Job {
	return &batchv1.Job{}
}
