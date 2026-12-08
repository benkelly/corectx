//go:build !linux

package live

import "errors"

// CopyMapped needs openat2, so it works on Linux only.
func CopyMapped(root string, maps []Mapping, dir string, limits Limits) ([]string, []Skip, error) {
	return nil, nil, errors.New("copying mapped files needs Linux")
}
