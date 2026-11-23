//go:build !windows

package selfupdate

import (
	"os"
	"syscall"
)

// CanReexec reports whether in-process execve hot-swap is supported on this OS.
func CanReexec() bool { return true }

// Reexec replaces the current process in-place with binaryPath, keeping the same PID and stdio descriptors.
func Reexec(binaryPath string, args []string, extraEnv []string) error {
	argv := append([]string{binaryPath}, args...)
	env := append(os.Environ(), extraEnv...)
	return syscall.Exec(binaryPath, argv, env)
}
