package live

import (
	"strconv"
	"strings"
)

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
// A line is: address, permissions, offset, device, inode, then the path, which can hold
// spaces.
func ParseMaps(b []byte) []Mapping {
	var out []Mapping
	seen := map[string]bool{}
	for line := range strings.Lines(string(b)) {
		rest := strings.TrimRight(line, "\n")
		var f [5]string
		for i := range f {
			f[i], rest, _ = strings.Cut(strings.TrimLeft(rest, " "), " ")
		}
		path := strings.TrimLeft(rest, " ")
		if !strings.HasPrefix(path, "/") {
			continue // anonymous memory, [stack], [heap], [vdso]
		}
		m := Mapping{Path: path}
		m.Path, m.Deleted = strings.CutSuffix(path, " (deleted)")
		major, minor, _ := strings.Cut(f[3], ":")
		maj, err1 := strconv.ParseUint(major, 16, 32)
		mnr, err2 := strconv.ParseUint(minor, 16, 32)
		ino, err3 := strconv.ParseUint(f[4], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || seen[m.Path] {
			continue
		}
		m.Major, m.Minor, m.Inode = uint32(maj), uint32(mnr), ino
		seen[m.Path] = true
		out = append(out, m)
	}
	return out
}
