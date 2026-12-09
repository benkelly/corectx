//go:build !linux

package live

import "syscall"

// debuggerAttr starts the debugger in its own process group. Pdeathsig is Linux only.
func debuggerAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
