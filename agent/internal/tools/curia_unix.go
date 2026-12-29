//go:build unix

package tools

import "syscall"

// isProcessAlive checks whether a process with the given PID is alive and
// owned by the current user (signal 0 succeeds). Returning false on EPERM
// prevents trusting a recycled PID owned by another user.
func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}
