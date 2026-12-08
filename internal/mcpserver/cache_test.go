package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// slowStore writes the core, waits, then writes the binary, like a slow S3 download.
type slowStore struct{ dirStore }

func (slowStore) Fetch(_ context.Context, _, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "core"), []byte("CORE"), 0o644); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	return os.WriteFile(filepath.Join(dir, "binary"), []byte("ELF"), 0o644)
}

// TestFetchSharedCache: two processes (two handlers) share one cache folder, as two
// stdio servers on one laptop do. Neither may break the download of the other.
func TestFetchSharedCache(t *testing.T) {
	cache := t.TempDir()
	a := &handlers{store: slowStore{}, cache: cache}
	b := &handlers{store: slowStore{}, cache: cache}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, h := range []*handlers{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 50 * time.Millisecond)
			dir, err := h.fetch(t.Context(), "1796653023-10255")
			if err == nil {
				for _, f := range []string{"core", "binary"} {
					if _, serr := os.Stat(filepath.Join(dir, f)); serr != nil {
						err = errors.Join(err, serr)
					}
				}
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("fetch %d: %v", i, err)
		}
	}
}
