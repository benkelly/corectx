package analyse

import (
	"errors"
	"io/fs"
)

// maxFDCount is the most names that CountFDs counts.
const maxFDCount = 1048576

type namesReader interface {
	Readdirnames(n int) ([]string, error)
}

// CountFDs counts the names in the folder dir of fsys.
func CountFDs(fsys fs.FS, dir string) (n int, capped bool, err error) {
	return 0, false, errors.New("not built")
}

func countNames(d namesReader, limit int) (int, bool, error) {
	return 0, false, errors.New("not built")
}
