//go:build windows

package sandbox

import (
	"github.com/unicompute/obj1/internal/winjob"
)

// JobObjectSandbox encapsulates a Win32 JobObject.
type JobObjectSandbox struct {
	job *winjob.Job
	cfg SandboxConfig
}

// NewJobObjectSandbox creates and configures a Win32 JobObject with strict governance limits.
func NewJobObjectSandbox(cfg SandboxConfig) (*JobObjectSandbox, error) {
	if cfg.MaxProcesses == 0 {
		cfg.MaxProcesses = 4
	}

	job, err := winjob.New(winjob.Config{
		MaxMemoryBytes: cfg.MaxMemoryBytes,
		MaxProcesses:   cfg.MaxProcesses,
		IdlePriority:   cfg.IdlePriority,
		KillOnClose:    cfg.KillOnClose,
	})
	if err != nil {
		return nil, err
	}

	return &JobObjectSandbox{
		job: job,
		cfg: cfg,
	}, nil
}

// AssignProcess assigns an OS process ID to the JobObject.
func (s *JobObjectSandbox) AssignProcess(pid int) error {
	return s.job.AssignPID(pid)
}

// Close terminates all processes in the job (if KillOnClose is set) and releases the handle.
func (s *JobObjectSandbox) Close() error {
	return s.job.Close()
}
