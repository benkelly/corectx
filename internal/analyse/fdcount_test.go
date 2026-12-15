package analyse

import (
	"io"
	"testing"
)

// chunks gives names in chunks of 4, up to n names.
type chunks struct{ n, given int }

func (c *chunks) Readdirnames(max int) ([]string, error) {
	k := min(4, c.n-c.given)
	if k == 0 {
		return nil, io.EOF
	}
	c.given += k
	return make([]string, k), nil
}

// TestCountFDsLimit: the count stops at the limit, and says so.
func TestCountFDsLimit(t *testing.T) {
	for _, tc := range []struct {
		names, limit, want int
		capped             bool
	}{{0, 10, 0, false}, {9, 10, 9, false}, {10, 10, 10, true}, {50, 10, 10, true}} {
		c := &chunks{n: tc.names}
		n, capped, err := countNames(c, tc.limit)
		if err != nil || n != tc.want || capped != tc.capped {
			t.Errorf("%d names, limit %d: %d, capped %t, %v; want %d, %t", tc.names, tc.limit, n, capped, err, tc.want, tc.capped)
		}
		if c.given > tc.limit+4 {
			t.Errorf("%d names, limit %d: read %d names, want to stop near the limit", tc.names, tc.limit, c.given)
		}
	}
}
