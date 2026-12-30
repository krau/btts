//go:build windows

package audit

import "os"

// openAppendNoFollow opens path on Windows after the caller verifies via Lstat
// that any existing target is a regular file (rejecting symlinks/reparse points and directories).
// Windows relies on OS ACLs rather than POSIX 0600 file modes.
func openAppendNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}
