//go:build windows

package nat

import (
	"errors"
	"syscall"
)

func isTransientErrno(err error) bool {
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno == syscall.Errno(10052) || errno == syscall.Errno(10054)
	}
	return false
}
