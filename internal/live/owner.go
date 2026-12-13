package live

import (
	"cmp"
	"context"
	"log/slog"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ownerTimeout bounds the read of a ReplicaSet, so that a slow API server cannot hold a request.
const ownerTimeout = 5 * time.Second

// owner returns the owner of the pod: its controller, and for a ReplicaSet, the
// controller of the ReplicaSet. If the read fails, the owner is the ReplicaSet.
func (c *Controller) owner(ctx context.Context, pod *corev1.Pod) analyse.Owner {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return analyse.Owner{Kind: "Pod", Name: pod.Name}
	}
	o := analyse.Owner{Kind: ref.Kind, Name: ref.Name}
	if ref.Kind != "ReplicaSet" {
		return o
	}
	ctx, cancel := context.WithTimeout(ctx, ownerTimeout)
	defer cancel()
	rs, err := c.Kube.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		cmp.Or(c.Events, slog.Default()).Warn("live controller: read the owner of the pod", "namespace", pod.Namespace, "pod", pod.Name, "error", err)
		return o
	}
	if r := metav1.GetControllerOf(rs); r != nil {
		return analyse.Owner{Kind: r.Kind, Name: r.Name}
	}
	return o
}

// imageID returns the image digest of a container of the pod, or "".
func imageID(pod *corev1.Pod, container string) string {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == container {
			return s.ImageID
		}
	}
	return ""
}
