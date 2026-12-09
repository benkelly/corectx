package live

import "syscall"

// debuggerAttr starts the debugger in its own process group. If the Job dies, the kernel
// kills the debugger, and the target resumes.
func debuggerAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
