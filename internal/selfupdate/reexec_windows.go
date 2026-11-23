//go:build windows

package selfupdate

import "errors"

// CanReexec reports whether in-process execve hot-swap is supported on this OS.
func CanReexec() bool { return false }

// Reexec is not supported on Windows; callers must restart the MCP server process.
func Reexec(string, []string, []string) error {
	return errors.New("in-process hot-swap is not supported on Windows; restart the MCP server to pick up the new binary")
}
