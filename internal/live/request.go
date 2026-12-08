// Package live runs approved InspectRequest objects as short Jobs on the node of a pod.
package live

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Resource is the InspectRequest custom resource that the chart installs.
var Resource = schema.GroupVersionResource{Group: "corectx.dev", Version: "v1alpha1", Resource: "inspectrequests"}

// WaitingForApproval starts the status message of a request that waits for a person.
const WaitingForApproval = "waiting for approval"

const (
	Pending = "Pending"
	Running = "Running"
	Done    = "Done"
	Failed  = "Failed"
	Refused = "Refused"
)

type Approval struct {
	By         string `json:"by"`
	BreakGlass bool   `json:"breakGlass,omitempty"`
	PodUID     string `json:"podUID"`
}

type Spec struct {
	Requester string    `json:"requester"`
	Pod       string    `json:"pod"`
	Container string    `json:"container,omitempty"`
	Process   string    `json:"process,omitempty"`
	Kind      string    `json:"kind"`
	Seconds   int       `json:"seconds,omitempty"`
	Full      bool      `json:"full,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Approval  *Approval `json:"approval,omitempty"`
}

type Status struct {
	Phase      string       `json:"phase,omitempty"`
	PodUID     string       `json:"podUID,omitempty"`
	ResultID   string       `json:"resultID,omitempty"`
	Message    string       `json:"message,omitempty"`
	JobName    string       `json:"jobName,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

type Request struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              Spec   `json:"spec"`
	Status            Status `json:"status,omitempty"`
}

// ParseAutoApprove reads CORECTX_LIVE_AUTO_APPROVE. Not set means ping and stats. Set but
// empty means no kind runs without an approval. Other kinds need capabilities, so a name
// other than ping or stats is an error.
func ParseAutoApprove(value string, set bool) ([]string, error) {
	if !set {
		return []string{"ping", "stats"}, nil
	}
	var kinds []string
	for k := range strings.SplitSeq(value, ",") {
		k = strings.TrimSpace(k)
		switch k {
		case "":
		case "ping", "stats":
			kinds = append(kinds, k)
		default:
			return nil, fmt.Errorf("CORECTX_LIVE_AUTO_APPROVE: %q is not ping or stats. Other kinds always need an approval", k)
		}
	}
	return kinds, nil
}
