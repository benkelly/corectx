//go:build live && linux

package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benkelly/corectx/internal/testbin"
)

// TestLiveMemfdPath: a real process with an executable mapping of a memfd named
// "x/../../../../ESCAPE". The helper runs as root, and must leave no file outside the
// crash folder.
func TestLiveMemfdPath(t *testing.T) {
	pid := testbin.MemfdTarget(t)
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil || !strings.Contains(string(maps), "/memfd:"+testbin.MemfdName) {
		t.Fatalf("maps has no memfd %q: %v\n%s", testbin.MemfdName, err, maps)
	}
	sandbox := t.TempDir()
	base := filepath.Join(sandbox, "a", "b", "c", "d", "base")
	if err := Collect(base, "/proc", pid, 11, 1796648520, strings.NewReader("CORE")); err != nil {
		t.Fatal(err)
	}
	noEscape(t, sandbox, filepath.Join(base, "spool", fmt.Sprintf("1796648520-%d", pid)))
}
