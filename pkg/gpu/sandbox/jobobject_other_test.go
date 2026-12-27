//go:build !windows

package sandbox

import (
	"reflect"
	"testing"
)

func TestBuildSystemdRunArgs(t *testing.T) {
	got := BuildSystemdRunArgs(SandboxConfig{
		MaxMemoryBytes: 2 * 1024 * 1024 * 1024,
		MaxProcesses:   8,
		IdlePriority:   true,
	}, []string{"/usr/bin/gpu-worker", "--port", "9000"})

	want := []string{
		"--user", "--scope",
		"-p", "MemoryMax=2147483648",
		"-p", "CPUWeight=10",
		"-p", "TasksMax=8",
		"--",
		"/usr/bin/gpu-worker", "--port", "9000",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildSystemdRunArgs() = %v, want %v", got, want)
	}
}
