package analyse

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// CopyPath returns the path of a mapped file in a copy folder, relative to the folder.
// The path comes from /proc/<pid>/maps, which shows the name of a memfd as the target
// set it. So it refuses a memfd, a path that is not absolute, and a path with a ".." part.
func CopyPath(path string) (string, error) {
	switch {
	case strings.HasPrefix(path, "/memfd:"):
		return "", errors.New("a memfd has no file to copy")
	case !strings.HasPrefix(path, "/"):
		return "", errors.New("not an absolute path")
	case slices.Contains(strings.Split(path, "/"), ".."):
		return "", errors.New(`the path has a ".." part`)
	}
	rel := strings.TrimLeft(filepath.Clean(path), "/")
	if !filepath.IsLocal(rel) {
		return "", errors.New("the path is not under the copy folder")
	}
	return rel, nil
}

// CreateCopy creates the new file rel in root, for a copy. Each parent of rel must be a
// folder, not a link, and the file must not exist, so a copy never writes through a link.
func CreateCopy(root *os.Root, rel string) (*os.File, error) {
	if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		return nil, err
	}
	for p := filepath.Dir(rel); p != "."; p = filepath.Dir(p) {
		if fi, err := root.Lstat(p); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("%s is not a folder", p)
		}
	}
	return root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
}
