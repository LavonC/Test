// language: Go, file: pkg/remoteshell/executor.go, runtime: Go 1.22+, target: Windows/Linux/macOS

package remoteshell

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/unicompute/obj1/internal/capbuf"
)

const (
	MaxShellOutputBytes        = 24 * 1024 // 24 KiB cap per stream so JSON ShellResponse stays safely < 60 KiB SCTP limit
	DefaultMaxConcurrentShells = 2
)

type cappedBuffer struct {
	*capbuf.Buffer
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{Buffer: capbuf.New(limit)}
}

func (b *cappedBuffer) String() string {
	return b.StringWithNotice("\n[output truncated]")
}

// Executor defines interface for executing shell commands locally.
type Executor interface {
	Execute(ctx context.Context, req ShellRequest) ShellResponse
}

// SystemExecutor executes commands on the underlying operating system.
type SystemExecutor struct {
	slots chan struct{}
}

// NewSystemExecutor instantiates a cross-platform system shell executor with bounded concurrency.
func NewSystemExecutor() *SystemExecutor {
	return &SystemExecutor{
		slots: make(chan struct{}, DefaultMaxConcurrentShells),
	}
}

// Execute runs the requested command in a subshell, capturing stdout, stderr, exit code, and runtime.
func (e *SystemExecutor) Execute(ctx context.Context, req ShellRequest) ShellResponse {
	start := time.Now()

	if e.slots != nil {
		select {
		case e.slots <- struct{}{}:
			defer func() { <-e.slots }()
		default:
			return ShellResponse{
				ExecID:   req.ExecID,
				ExitCode: -1,
				Error:    "worker shell busy",
			}
		}
	}

	timeoutMs := clampShellTimeout(req.TimeoutMs)

	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	cmd := buildCommand(execCtx, req.Command, req.ShellType)

	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}

	if len(req.Env) > 0 {
		cmd.Env = append(os.Environ(), req.Env...)
	}

	stdoutBuf := newCappedBuffer(MaxShellOutputBytes)
	stderrBuf := newCappedBuffer(MaxShellOutputBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := runCommandWithProcessGroup(execCtx, cmd)
	elapsed := time.Since(start).Milliseconds()

	resp := ShellResponse{
		ExecID:     req.ExecID,
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		DurationMs: elapsed,
	}

	if runErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
			resp.ExitCode = exitErr.ExitCode()
		} else {
			resp.ExitCode = -1
		}

		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			resp.Error = "command execution timed out"
		} else {
			resp.Error = runErr.Error()
		}
	} else {
		resp.ExitCode = 0
	}

	return resp
}

func clampShellTimeout(timeoutMs int64) int64 {
	if timeoutMs <= 0 {
		return 30000 // default 30-second timeout
	}
	if timeoutMs > MaxShellTimeoutMs {
		return MaxShellTimeoutMs
	}
	return timeoutMs
}

// buildCommand selects the appropriate interpreter based on OS and requested shell type.
func buildCommand(ctx context.Context, command string, requestedShell ShellType) *exec.Cmd {
	if runtime.GOOS == "windows" {
		switch requestedShell {
		case ShellCmd:
			return exec.CommandContext(ctx, "cmd.exe", "/c", command)
		case ShellPowerShell, ShellAuto, "":
			return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command)
		default:
			// Fallback to powershell on Windows
			return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command)
		}
	}

	// Linux, macOS, Unix
	switch requestedShell {
	case ShellSh:
		return exec.CommandContext(ctx, "/bin/sh", "-c", command)
	case ShellBash, ShellAuto, "":
		if bashPath, err := exec.LookPath("bash"); err == nil {
			return exec.CommandContext(ctx, bashPath, "-c", command)
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c", command)
	default:
		return exec.CommandContext(ctx, "/bin/sh", "-c", command)
	}
}
