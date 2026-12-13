package capture

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

type terminated struct {
	ContainerID string `json:"containerID"`
}

type containerStatus struct {
	Name        string `json:"name"`
	Image       string `json:"image"`
	ImageID     string `json:"imageID"`
	ContainerID string `json:"containerID"`
	State       struct {
		Terminated *terminated `json:"terminated"`
	} `json:"state"`
	LastState struct {
		Terminated *terminated `json:"terminated"`
	} `json:"lastState"`
}

type podList struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Status struct {
			ContainerStatuses     []containerStatus `json:"containerStatuses"`
			InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
		} `json:"status"`
	} `json:"items"`
}

// fill adds the pod, container, and image of m.ContainerID. A restarted container keeps
// its old ID only in lastState, and then the image fields describe the new container,
// so the image stays unknown.
func (l *podList) fill(m *Meta) bool {
	if m.ContainerID == "" {
		return false
	}
	is := func(id string) bool { return strings.HasSuffix(id, "://"+m.ContainerID) }
	for _, p := range l.Items {
		for _, c := range append(p.Status.ContainerStatuses, p.Status.InitContainerStatuses...) {
			current := is(c.ContainerID) || (c.State.Terminated != nil && is(c.State.Terminated.ContainerID))
			previous := c.LastState.Terminated != nil && is(c.LastState.Terminated.ContainerID)
			if !current && !previous {
				continue
			}
			m.Namespace, m.Pod, m.Container = p.Metadata.Namespace, p.Metadata.Name, c.Name
			if current {
				m.Image, m.ImageID = c.Image, c.ImageID
			} else {
				m.Errors = append(m.Errors, "image unknown: the container restarted before the lookup")
			}
			return true
		}
	}
	return false
}

// kube is a minimal in-cluster API client that lists the pods on one node.
type kube struct {
	base   string
	client *http.Client
	token  string // the token file
}

// kubeTimeout bounds each read of the owner, so that a slow API server cannot hold a crash.
var kubeTimeout = 5 * time.Second

func newKube() (*kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return nil, fmt.Errorf("not running in a cluster")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("no certificates in %s/ca.crt", saDir)
	}
	return &kube{
		base:   "https://" + net.JoinHostPort(host, port),
		client: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
		token:  saDir + "/token",
	}, nil
}

func (k *kube) podsOnNode(ctx context.Context, node string) (*podList, error) {
	u := k.base + "/api/v1/pods?fieldSelector=" + url.QueryEscape("spec.nodeName="+node)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// The kubelet rotates the token file, so read it for each request.
	token, err := os.ReadFile(k.token)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list pods: %s", resp.Status)
	}
	var l podList
	return &l, json.NewDecoder(resp.Body).Decode(&l)
}
