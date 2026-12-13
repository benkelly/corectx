package analyse

import (
	"context"
	"time"
)

// Owner is the workload that owns a pod: its controller, and for a ReplicaSet, the
// controller of the ReplicaSet. A pod with no controller is its own owner.
type Owner struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Mapped is one executable mapping of a file, and its build ID or the reason for none.
type Mapped struct {
	Path string `json:"path"`
	Exe  bool   `json:"exe,omitempty"`
	ID   string `json:"id,omitempty"`
	None string `json:"none,omitempty"`
}

// ExecMemory counts the executable mappings with no file, of a deleted file, and of a memfd.
type ExecMemory struct {
	NoFile  int `json:"no_file"`
	Deleted int `json:"deleted"`
	Memfd   int `json:"memfd"`
}

// MapsEntry is one executable mapping of a file in /proc/<pid>/maps. Path is text from
// the target, with no " (deleted)" suffix.
type MapsEntry struct {
	Range string
	Path  string
	Memfd bool
}

// MaxMapped is the most mapped files that a result lists, the limit of CopyMapped.
const MaxMapped = 512

// MappedHashTotal bounds the hashes of all mapped files of one result together.
var MappedHashTotal = HashLimits{Size: 1 << 30, Time: 30 * time.Second}

// ExecMaps reads the executable mappings of /proc/<pid>/maps.
func ExecMaps(maps string) (files []MapsEntry, mem ExecMemory) {
	return nil, mem
}

// ReadBuildIDs reads the build ID of each file.
func ReadBuildIDs(ctx context.Context, paths []string, each, total HashLimits) []Build {
	return make([]Build, len(paths))
}
