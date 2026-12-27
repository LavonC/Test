//go:build windows

package remoteshell

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/unicompute/obj1/internal/winjob"
)

func runCommandWithProcessGroup(ctx context.Context, cmd *exec.Cmd) error {
	job, err := winjob.New(winjob.Config{KillOnClose: true})
	hasJob := err == nil

	var jobMu sync.Mutex
	var assigned bool

	closeJob := func() {
		jobMu.Lock()
		j := job
		job = nil
		jobMu.Unlock()
		if hasJob && j != nil {
			_ = j.Close()
		}
	}
	defer closeJob()

	killTree := func() {
		jobMu.Lock()
		isAssigned := assigned
		j := job
		if isAssigned && j != nil {
			_ = j.Terminate(1)
			job = nil
		}
		jobMu.Unlock()

		if isAssigned {
			if j != nil {
				_ = j.Close()
			}
			return
		}
		if cmd.Process != nil {
			_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
			_ = cmd.Process.Kill()
		}
	}

	cmd.Cancel = func() error {
		killTree()
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		return err
	}

	if hasJob && cmd.Process != nil {
		jobMu.Lock()
		if job != nil && job.AssignPID(cmd.Process.Pid) == nil {
			assigned = true
		}
		jobMu.Unlock()
	}

	if ctx.Err() != nil {
		killTree()
	}

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		killTree()
	}
	return waitErr
}
