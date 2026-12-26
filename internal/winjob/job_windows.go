//go:build windows

// Package winjob wraps the Win32 JobObject API for process-tree containment
// and resource limits on Windows.
package winjob

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
	procOpenProcess              = kernel32.NewProc("OpenProcess")
	procCloseHandle              = kernel32.NewProc("CloseHandle")
)

const (
	jobObjectExtendedLimitInformationClass = 9

	jobObjectLimitActiveProcess = 0x00000008
	jobObjectLimitPriorityClass = 0x00000020
	jobObjectLimitProcessMemory = 0x00000100
	jobObjectLimitJobMemory     = 0x00000200
	jobObjectLimitKillOnClose   = 0x00002000

	idlePriorityClass = 0x00000040

	processSetQuota  = 0x0100
	processTerminate = 0x0001
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Config configures Win32 JobObject limits.
type Config struct {
	MaxMemoryBytes uint64
	MaxProcesses   uint32
	IdlePriority   bool
	KillOnClose    bool
}

// Job encapsulates a Win32 JobObject handle.
type Job struct {
	mu     sync.Mutex
	handle syscall.Handle
	closed bool
}

// New creates and configures a Win32 JobObject according to cfg.
func New(cfg Config) (*Job, error) {
	ret, _, err := procCreateJobObjectW.Call(0, 0)
	if ret == 0 {
		return nil, fmt.Errorf("CreateJobObjectW failed: %w", err)
	}
	jobHandle := syscall.Handle(ret)

	var info jobObjectExtendedLimitInformation
	var limitFlags uint32

	if cfg.KillOnClose {
		limitFlags |= jobObjectLimitKillOnClose
	}
	if cfg.IdlePriority {
		limitFlags |= jobObjectLimitPriorityClass
		info.BasicLimitInformation.PriorityClass = idlePriorityClass
	}
	if cfg.MaxProcesses > 0 {
		limitFlags |= jobObjectLimitActiveProcess
		info.BasicLimitInformation.ActiveProcessLimit = cfg.MaxProcesses
	}
	if cfg.MaxMemoryBytes > 0 {
		limitFlags |= jobObjectLimitProcessMemory | jobObjectLimitJobMemory
		info.ProcessMemoryLimit = uintptr(cfg.MaxMemoryBytes)
		info.JobMemoryLimit = uintptr(cfg.MaxMemoryBytes)
	}

	if limitFlags != 0 {
		info.BasicLimitInformation.LimitFlags = limitFlags
		setRet, _, setErr := procSetInformationJobObject.Call(
			uintptr(jobHandle),
			uintptr(jobObjectExtendedLimitInformationClass),
			uintptr(unsafe.Pointer(&info)),
			uintptr(unsafe.Sizeof(info)),
		)
		if setRet == 0 {
			_, _, _ = procCloseHandle.Call(uintptr(jobHandle))
			return nil, fmt.Errorf("SetInformationJobObject failed: %w", setErr)
		}
	}

	return &Job{
		handle: jobHandle,
	}, nil
}

// AssignPID assigns an OS process ID to the JobObject.
func (j *Job) AssignPID(pid int) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed || j.handle == 0 {
		return fmt.Errorf("cannot assign process to closed JobObject")
	}

	desiredAccess := processSetQuota | processTerminate
	pHandleRet, _, err := procOpenProcess.Call(uintptr(desiredAccess), 0, uintptr(pid))
	if pHandleRet == 0 {
		return fmt.Errorf("OpenProcess(pid=%d) failed: %w", pid, err)
	}
	pHandle := syscall.Handle(pHandleRet)
	defer func() { _, _, _ = procCloseHandle.Call(uintptr(pHandle)) }()

	assignRet, _, assignErr := procAssignProcessToJobObject.Call(uintptr(j.handle), uintptr(pHandle))
	if assignRet == 0 {
		return fmt.Errorf("AssignProcessToJobObject(pid=%d) failed: %w", pid, assignErr)
	}
	return nil
}

// Terminate terminates all processes currently associated with the JobObject.
func (j *Job) Terminate(exitCode uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed || j.handle == 0 {
		return nil
	}

	ret, _, err := procTerminateJobObject.Call(uintptr(j.handle), uintptr(exitCode))
	if ret == 0 {
		return fmt.Errorf("TerminateJobObject failed: %w", err)
	}
	return nil
}

// Close releases the JobObject handle (terminating assigned processes if KillOnClose is set).
func (j *Job) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.closed {
		return nil
	}
	j.closed = true
	h := j.handle
	j.handle = 0

	if h == 0 {
		return nil
	}
	ret, _, err := procCloseHandle.Call(uintptr(h))
	if ret == 0 {
		return fmt.Errorf("CloseHandle failed: %w", err)
	}
	return nil
}
