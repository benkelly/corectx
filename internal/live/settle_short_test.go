//go:build !live

package live

import "time"

// The unit tests watch a target for a short time after a debugger. The live tests keep
// the real time of settleFor.
func init() { settleFor = 200 * time.Millisecond }
