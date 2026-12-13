package mcpserver

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Baselines connects the MCP server to the approved InspectBaseline objects (M6).
type Baselines struct {
	Dyn          dynamic.Interface
	Compare      []string      // baselines.compare, the org default
	Show         []string      // baselines.show: the hint classes on a card
	Names        bool          // baselines.names
	KeepReplaced time.Duration // baselines.keepReplaced
}

// BaselineResource is the InspectBaseline resource.
var BaselineResource = schema.GroupVersionResource{Group: "corectx.dev", Version: "v1alpha1", Resource: "inspectbaselines"}
