package analyse

import (
	"context"
	"debug/buildinfo"
	"time"
)

// Build names the build of an executable. Every string is text from the target.
type Build struct {
	ID       string `json:"id,omitempty"`   // gnu:<hex>, go:<id>, or sha256:<hex>
	None     string `json:"none,omitempty"` // why there is no ID
	Module   string `json:"module,omitempty"`
	Version  string `json:"version,omitempty"`
	Revision string `json:"revision,omitempty"`
	Modified bool   `json:"modified,omitempty"`
}

// HashLimits bound the hash of a file with no build ID note.
type HashLimits struct {
	Size int64
	Time time.Duration
}

var DefaultHashLimits = HashLimits{}

var readGoInfo = buildinfo.Read

// ReadBuild reads the build ID and the Go build information of the file at path.
func ReadBuild(ctx context.Context, path string, limits HashLimits) Build {
	return Build{}
}

// Line is the text of the BUILD line of a card.
func (b *Build) Line() string { return "" }
