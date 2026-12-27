//go:build !windows

package nat

func isTransientErrno(_ error) bool {
	return false
}
