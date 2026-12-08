package live

// Mapping is one file that a process maps, from /proc/<pid>/maps.
type Mapping struct {
	Major, Minor uint32
	Inode        uint64
	Path         string
	Deleted      bool
}

// Skip is a mapped file that the copy left out, and why.
type Skip struct {
	Path, Reason string
}

// ParseMaps returns the files in /proc/<pid>/maps, each once, in the order of the file.
func ParseMaps(b []byte) []Mapping {
	return nil
}
