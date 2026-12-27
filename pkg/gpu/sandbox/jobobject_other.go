//go:build !windows

package sandbox

import (
	"errors"
	"fmt"
	"log"
	"syscall"
)

// JobObjectSandbox enforces Unix process priority governance and exposes systemd-run cgroups v2 helpers.
type JobObjectSandbox struct {
	cfg SandboxConfig
}

// NewJobObjectSandbox creates a new Unix/Linux sandbox instance.
func NewJobObjectSandbox(cfg SandboxConfig) (*JobObjectSandbox, error) {
	return &JobObjectSandbox{cfg: cfg}, nil
}

// AssignProcess applies idle nice priority (19) when IdlePriority is configured.
// EPERM and EACCES are logged as warnings and ignored; other errors are returned.
func (s *JobObjectSandbox) AssignProcess(pid int) error {
	if s.cfg.IdlePriority {
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, 19); err != nil {
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
				log.Printf("[WARN] sandbox: Setpriority(pid=%d, nice=19) permission denied: %v", pid, err)
				return nil
			}
			return fmt.Errorf("set process priority for pid %d: %w", pid, err)
		}
	}
	return nil
}

// Close releases sandbox resources.
func (s *JobObjectSandbox) Close() error {
	return nil
}

// BuildSystemdRunArgs builds arguments for `systemd-run` using cgroups v2 user scopes
// (MemoryMax, CPUWeight=10 when IdlePriority is set, and TasksMax) for child GPU workers.
func BuildSystemdRunArgs(cfg SandboxConfig, cmdArgs []string) []string {
	args := []string{"--user", "--scope"}
	if cfg.MaxMemoryBytes > 0 {
		args = append(args, "-p", fmt.Sprintf("MemoryMax=%d", cfg.MaxMemoryBytes))
	}
	if cfg.IdlePriority {
		args = append(args, "-p", "CPUWeight=10")
	}
	if cfg.MaxProcesses > 0 {
		args = append(args, "-p", fmt.Sprintf("TasksMax=%d", cfg.MaxProcesses))
	}
	if len(cmdArgs) > 0 {
		args = append(args, "--")
		args = append(args, cmdArgs...)
	}
	return args
}
