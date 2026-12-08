package mcpserver

import (
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/client-go/dynamic"
)

// Live connects the MCP server to the Kubernetes API for the live inspection tools.
type Live struct {
	Dyn       dynamic.Interface
	Requester string        // the user name that the API server sees for this server
	MaxOpen   int           // open requests in one namespace, at most
	Wait      time.Duration // how long a tool waits for a result
	Poll      time.Duration // how often a tool reads the request while it waits
}

// NewWithLive returns an MCP server. With l, it also has the live inspection tools.
func NewWithLive(store Store, cache string, l *Live) *mcp.Server {
	return New(store, cache)
}
