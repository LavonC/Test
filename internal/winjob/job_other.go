//go:build !windows

// Package winjob wraps the Win32 JobObject API for process-tree containment
// and resource limits on Windows.
package winjob

import "errors"

// ErrUnsupported indicates that Win32 JobObjects are unavailable on this OS.
var ErrUnsupported = errors.New("winjob: Windows JobObjects are not supported on this platform")

// Config configures Win32 JobObject limits.
type Config struct {
	MaxMemoryBytes uint64
	MaxProcesses   uint32
	IdlePriority   bool
	KillOnClose    bool
}

// Job is a stub handle on non-Windows platforms.
type Job struct{}

// New returns ErrUnsupported on non-Windows platforms.
func New(cfg Config) (*Job, error) {
	return nil, ErrUnsupported
}

// AssignPID returns ErrUnsupported on non-Windows platforms.
func (j *Job) AssignPID(pid int) error {
	return ErrUnsupported
}

// Terminate returns ErrUnsupported on non-Windows platforms.
func (j *Job) Terminate(exitCode uint32) error {
	return ErrUnsupported
}

// Close is a no-op on non-Windows platforms.
func (j *Job) Close() error {
	return nil
}
