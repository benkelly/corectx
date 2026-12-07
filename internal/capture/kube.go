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
// its old ID only in lastState, so all three ID fields are checked.
func (l *podList) fill(m *Meta) bool {
	for _, p := range l.Items {
		for _, c := range append(p.Status.ContainerStatuses, p.Status.InitContainerStatuses...) {
			ids := []string{c.ContainerID}
			for _, t := range []*terminated{c.State.Terminated, c.LastState.Terminated} {
				if t != nil {
					ids = append(ids, t.ContainerID)
				}
			}
			for _, id := range ids {
				if m.ContainerID != "" && strings.HasSuffix(id, "://"+m.ContainerID) {
					m.Namespace, m.Pod, m.Container = p.Metadata.Namespace, p.Metadata.Name, c.Name
					m.Image, m.ImageID = c.Image, c.ImageID
					return true
				}
			}
		}
	}
	return false
}

// kube is a minimal in-cluster API client that lists the pods on one node.
type kube struct {
	base   string
	token  string
	client *http.Client
}

func newKube() (*kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return nil, fmt.Errorf("not running in a cluster")
	}
	token, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return nil, err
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
		token:  strings.TrimSpace(string(token)),
		client: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
	}, nil
}

func (k *kube) podsOnNode(ctx context.Context, node string) (*podList, error) {
	u := k.base + "/api/v1/pods?fieldSelector=" + url.QueryEscape("spec.nodeName="+node)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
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
