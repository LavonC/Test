//go:build windows

package winjob

import (
	"os/exec"
	"testing"
)

func TestJob_LifecycleAndTerminate(t *testing.T) {
	job, err := New(Config{
		MaxMemoryBytes: 128 * 1024 * 1024,
		MaxProcesses:   4,
		IdlePriority:   true,
		KillOnClose:    true,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	cmd := exec.Command("cmd.exe", "/c", "ping -n 30 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		_ = job.Close()
		t.Fatalf("cmd.Start failed: %v", err)
	}

	if err := job.AssignPID(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = job.Close()
		t.Fatalf("AssignPID failed: %v", err)
	}

	if err := job.Terminate(42); err != nil {
		_ = cmd.Process.Kill()
		_ = job.Close()
		t.Fatalf("Terminate failed: %v", err)
	}

	_ = cmd.Wait()
	if err := job.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Idempotent close and safe calls after close.
	if err := job.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if err := job.Terminate(1); err != nil {
		t.Fatalf("Terminate after Close failed: %v", err)
	}
	if err := job.AssignPID(cmd.Process.Pid); err == nil {
		t.Fatalf("expected error from AssignPID after Close")
	}
}
