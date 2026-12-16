package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/live"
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

func liveCacheID(sec int64) string {
	return fmt.Sprintf("%010d-0c09f38d-c8b7-4181-a171-d6c586e4bae8", sec)
}

type fetchCount struct{ n int }

func (f *fetchCount) IDs(context.Context) ([]string, error) { return nil, nil }
func (f *fetchCount) Get(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("no")
}
func (f *fetchCount) Open(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("no")
}
func (f *fetchCount) Fetch(context.Context, string, string) error {
	f.n++
	return errors.New("downloaded")
}
func (f *fetchCount) LiveIDs(context.Context) ([]string, error) { return nil, nil }

// TestPruneLiveCache: the MCP cache drops a live core after live.keepCores. The age is
// the creation time in the ID, the same rule as the controller. A crash folder stays
// (L3 criterion 13, second half).
func TestPruneLiveCache(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	keep := 24 * time.Hour
	cache := t.TempDir()
	old := liveCacheID(now.Add(-keep).Unix())
	young := liveCacheID(now.Add(-keep).Add(time.Second).Unix())
	crash := "1000000000-10255" // old clock time, but not a live ID
	for _, name := range []string{old, young, crash, old + ".tmp-1"} {
		dir := filepath.Join(cache, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "core"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A fresh mtime must not save an old ID. An old mtime must not drop a crash.
	os.Chtimes(filepath.Join(cache, old), now, now)
	os.Chtimes(filepath.Join(cache, crash), now.Add(-48*time.Hour), now.Add(-48*time.Hour))
	if !live.IDPattern.MatchString(old) || live.IDPattern.MatchString(crash) {
		t.Fatalf("id shape: old %s crash %s", old, crash)
	}

	store := &fetchCount{}
	h := &handlers{store: store, cache: cache, keepCores: keep, now: func() time.Time { return now }}
	if _, err := h.fetch(t.Context(), crash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cache, old)); !os.IsNotExist(err) {
		t.Errorf("old live core: %v; want not exist", err)
	}
	if _, err := os.Stat(filepath.Join(cache, young, "core")); err != nil {
		t.Errorf("young live core: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, crash, "core")); err != nil {
		t.Errorf("crash: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, old+".tmp-1")); err != nil {
		t.Errorf("download temp: %v", err)
	}
	if _, err := h.fetch(t.Context(), old); err == nil || !strings.Contains(err.Error(), "keepCores") || store.n != 0 {
		t.Errorf("old id: err %v, downloads %d; want keepCores, and no download", err, store.n)
	}
	if _, err := os.Stat(filepath.Join(cache, old)); !os.IsNotExist(err) {
		t.Errorf("old live core after fetch: %v; want not exist", err)
	}

	kept := t.TempDir()
	if err := os.Mkdir(filepath.Join(kept, old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(kept, crash), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, crash, "core"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	idle := &handlers{store: store, cache: kept, now: func() time.Time { return now }}
	if _, err := idle.fetch(t.Context(), crash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(kept, old)); err != nil {
		t.Errorf("keepCores 0: %v; want the folder", err)
	}
}

// TestPruneLiveCacheIdle: the cache drops an old live core at start and on a timer.
// No fetch runs. The age comes from the fake clock.
func TestPruneLiveCacheIdle(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	keep := 24 * time.Hour
	cache := t.TempDir()
	old := liveCacheID(now.Add(-keep).Unix())
	if err := os.Mkdir(filepath.Join(cache, old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, old, "core"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(now.Unix())
	tick := make(chan time.Time)
	h := &handlers{
		cache: cache, keepCores: keep,
		now:   func() time.Time { return time.Unix(clock.Load(), 0).UTC() },
		after: func(time.Duration) <-chan time.Time { return tick },
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		h.pruneCacheLoop(ctx)
		close(done)
	}()
	waitGone(t, filepath.Join(cache, old))

	young := liveCacheID(now.Add(-time.Hour).Unix())
	if err := os.Mkdir(filepath.Join(cache, young), 0o755); err != nil {
		t.Fatal(err)
	}
	clock.Store(now.Add(keep).Unix())
	tick <- time.Now()
	waitGone(t, filepath.Join(cache, young))
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the loop did not stop")
	}
}

func waitGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s still exists; want not exist, with no fetch", path)
}

// TestPruneLiveCacheDeleteError: a core that cannot be deleted is logged with its ID.
func TestPruneLiveCacheDeleteError(t *testing.T) {
	var log bytes.Buffer
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	id := liveCacheID(now.Add(-48 * time.Hour).Unix())
	cache := t.TempDir()
	if err := os.Mkdir(filepath.Join(cache, id), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &handlers{
		cache: cache, keepCores: 24 * time.Hour,
		now:    func() time.Time { return now },
		events: slog.New(slog.NewTextHandler(&log, nil)),
		remove: func(string) error { return errors.New("busy") },
	}
	h.dropOldLiveCores()
	if !strings.Contains(log.String(), id) || !strings.Contains(log.String(), "busy") {
		t.Errorf("log %q; want the id and the error", log.String())
	}
	if _, err := os.Stat(filepath.Join(cache, id)); err != nil {
		t.Errorf("failed delete removed the folder: %v", err)
	}
}

// TestPruneLiveCacheMissingDir: a cache folder that does not exist yet is normal.
// The drop must not log it.
func TestPruneLiveCacheMissingDir(t *testing.T) {
	var log bytes.Buffer
	h := &handlers{
		cache: filepath.Join(t.TempDir(), "missing"), keepCores: time.Hour,
		now:    time.Now,
		events: slog.New(slog.NewTextHandler(&log, nil)),
	}
	h.dropOldLiveCores()
	if log.Len() != 0 {
		t.Errorf("log %q; a missing cache folder is not an error", log.String())
	}
}
