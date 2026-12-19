package capture

import (
	"testing"
)

// TestNamesOff: BL7 criterion 4. Without baselines.names, the helper does not read
// cmdline or environ. The reader fails the test if it is called.
func TestNamesOff(t *testing.T) {
	old := ReadProcText
	t.Cleanup(func() { ReadProcText = old })
	ReadProcText = func(path string, limit int) ([]byte, bool, error) {
		t.Errorf("read %s with names off", path)
		return nil, false, nil
	}
	CollectNames = false
	collectIn(t, countsProc(t, "Threads:\t1\nVmRSS:\t4 kB\n", 0))
}
