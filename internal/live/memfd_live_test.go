//go:build live && linux

package live

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benkelly/corectx/internal/testbin"
)

// TestLiveMemfdPath: the live copy of a real process with an executable mapping of a
// memfd named "x/../../../../ESCAPE" leaves no file outside the copy folder.
func TestLiveMemfdPath(t *testing.T) {
	pid := testbin.MemfdTarget(t)
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil || !strings.Contains(string(maps), "/memfd:"+testbin.MemfdName) {
		t.Fatalf("maps has no memfd %q: %v\n%s", testbin.MemfdName, err, maps)
	}
	sandbox := t.TempDir()
	dir := filepath.Join(sandbox, "a", "b", "c", "d", "copy")
	if _, _, err := CopyMapped(fmt.Sprintf("/proc/%d/root", pid), ParseMaps(maps), dir, DefaultLimits); err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(sandbox, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(p, dir+string(filepath.Separator)) {
			t.Errorf("a file outside the copy folder: %s", p)
		}
		return nil
	})
}
