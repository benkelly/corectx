package analyse

import (
	"errors"
	"io"
	"io/fs"
)

// maxFDCount is the most names that CountFDs counts.
const maxFDCount = 1048576

type namesReader interface {
	Readdirnames(n int) ([]string, error)
}

// CountFDs counts the names in the folder dir of fsys, such as <pid>/fd of /proc. It
// only lists the folder: it never stats, follows, or opens an entry, because an entry
// of fd can link to a FIFO or a device. capped is true at maxFDCount names.
func CountFDs(fsys fs.FS, dir string) (n int, capped bool, err error) {
	f, err := fsys.Open(dir)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	d, ok := f.(namesReader)
	if !ok {
		return 0, false, errors.New(dir + ": the folder cannot list names only")
	}
	return countNames(d, maxFDCount)
}

func countNames(d namesReader, limit int) (int, bool, error) {
	n := 0
	for {
		names, err := d.Readdirnames(1024)
		n += len(names)
		switch {
		case n >= limit:
			return limit, true, nil
		case err == io.EOF:
			return n, false, nil
		case err != nil:
			return n, false, err
		}
	}
}
