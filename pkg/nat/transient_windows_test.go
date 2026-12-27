//go:build windows

package nat

import (
	"fmt"
	"syscall"
	"testing"
)

func TestIsTransientSocketError_WindowsErrno(t *testing.T) {
	errReset := fmt.Errorf("wrapped: %w", syscall.Errno(10054))
	errNetReset := fmt.Errorf("wrapped: %w", syscall.Errno(10052))
	errTimeout := fmt.Errorf("wrapped: %w", syscall.Errno(10060))

	if !IsTransientSocketError(errReset) {
		t.Fatalf("expected WSAECONNRESET errno 10054 to be transient")
	}
	if !IsTransientSocketError(errNetReset) {
		t.Fatalf("expected WSAENETRESET errno 10052 to be transient")
	}
	if IsTransientSocketError(errTimeout) {
		t.Fatalf("expected WSAETIMEDOUT errno 10060 not to be transient")
	}
}
