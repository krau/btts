//go:build !windows

package audit

import (
	"os"
	"syscall"
)

// openAppendNoFollow opens path without following symlinks and with O_NONBLOCK
// so a raced FIFO at path cannot block startup before the post-open IsRegular check.
func openAppendNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
}
