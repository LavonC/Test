package gpu

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/unicompute/obj1/pkg/gpu/hipify"
	"github.com/unicompute/obj1/pkg/gpu/onnx"
	"github.com/unicompute/obj1/pkg/gpu/sandbox"
	"github.com/unicompute/obj1/pkg/gpu/watchdog"
)

// ManagerConfig configures the node's GPU subsystem.
type ManagerConfig struct {
	StorageDir          string
	MaxMemoryBytes      uint64
	PreferredBackend    ExecutionBackend
	WatchdogInterval    time.Duration
	UserActiveThreshold time.Duration
	ResumeGracePeriod   time.Duration
	IgnoreBattery       bool
	IgnoreUserActivity  bool
}

// Manager orchestrates hardware probing, sandboxing, watchdog, and execution for Objective 3.
type Manager struct {
	mu           sync.RWMutex
	execMu       sync.Mutex
	cfg          ManagerConfig
	profile      GPUProfile
	watchdog     *watchdog.Watchdog
	sandbox      sandbox.Sandbox
	activeEngine *onnx.SessionEngine
	activeJobID  string
	probing      bool
	started      bool
	closed       bool

	onPreemptAlert func(jobID, reason string)
}

// NewManager creates and initializes the Objective 3 GPU manager.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.MaxMemoryBytes == 0 {
		cfg.MaxMemoryBytes = 2048 * 1024 * 1024 // 2 GiB default
	}
	if cfg.StorageDir == "" {
		cfg.StorageDir = filepath.Join(os.TempDir(), "unicompute_gpu")
	}

	// 1. Probe local graphics hardware
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	profile, err := ProbeHardware(ctx)
	cancel()
	if err != nil {
		profile = GPUProfile{
			Vendor:            VendorUnknown,
			DeviceName:        "Fallback CPU Execution",
			SupportedBackends: []ExecutionBackend{BackendCPU},
			Timestamp:         time.Now(),
		}
	}

	// 2. Initialize OS Resource Governance Sandbox
	sb, err := sandbox.NewJobObjectSandbox(sandbox.SandboxConfig{
		MaxMemoryBytes: cfg.MaxMemoryBytes,
		MaxProcesses:   4,
		IdlePriority:   true,
		KillOnClose:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize GPU sandbox: %w", err)
	}

	m := &Manager{
		cfg:     cfg,
		profile: profile,
		sandbox: sb,
	}

	// 3. Initialize low-latency 50 ms Watchdog
	wd := watchdog.NewWatchdog(watchdog.Config{
		PollInterval:        cfg.WatchdogInterval,
		UserActiveThreshold: cfg.UserActiveThreshold,
		ResumeGracePeriod:   cfg.ResumeGracePeriod,
		IgnoreBattery:       cfg.IgnoreBattery,
		IgnoreUserActivity:  cfg.IgnoreUserActivity,
	}, m.handleWatchdogPause, m.handleWatchdogResume)

	m.watchdog = wd
	return m, nil
}

// Start begins background watchdog monitoring.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()

	m.watchdog.Start()
}

// SetOnPreemptAlert sets a callback triggered when watchdog pauses a running job.
func (m *Manager) SetOnPreemptAlert(fn func(jobID, reason string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onPreemptAlert = fn
}

func (m *Manager) handleWatchdogPause(reason string) {
	m.mu.Lock()
	engine := m.activeEngine
	jobID := m.activeJobID
	preemptFn := m.onPreemptAlert
	m.mu.Unlock()

	if engine != nil {
		engine.TriggerPreempt(reason)
	}
	if preemptFn != nil && jobID != "" {
		preemptFn(jobID, reason)
	}
}

func (m *Manager) handleWatchdogResume() {
	// Auto-resumed state acknowledged; scheduler or node can re-trigger pending work
}

// Profile returns discovered hardware specifications, refreshing via ProbeHardware
// when the cached snapshot is older than 3 seconds and no probe is in flight.
func (m *Manager) Profile() GPUProfile {
	m.mu.RLock()
	profile := m.profile
	stale := !m.closed && !m.probing && time.Since(m.profile.Timestamp) > 3*time.Second
	m.mu.RUnlock()

	if !stale {
		return profile
	}

	m.mu.Lock()
	if m.closed || m.probing || time.Since(m.profile.Timestamp) <= 3*time.Second {
		profile = m.profile
		m.mu.Unlock()
		return profile
	}
	m.probing = true
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	refreshed, err := ProbeHardware(ctx)
	cancel()

	m.mu.Lock()
	m.probing = false
	if err == nil && !m.closed {
		m.profile = refreshed
		profile = refreshed
	} else {
		profile = m.profile
	}
	m.mu.Unlock()
	return profile
}

// WatchdogStatus returns the current power and user input status.
func (m *Manager) WatchdogStatus() watchdog.Status {
	return m.watchdog.Status()
}

// AssignProcess attaches an OS process to the GPU manager sandbox.
func (m *Manager) AssignProcess(pid int) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sandbox == nil {
		return fmt.Errorf("sandbox not initialized")
	}
	return m.sandbox.AssignProcess(pid)
}

// ExecuteTask processes a GPU computation request with strict sandboxing and preemption support.
func (m *Manager) ExecuteTask(ctx context.Context, req GPUTaskRequest) GPUTaskResponse {
	m.execMu.Lock()
	defer m.execMu.Unlock()

	start := time.Now()
	resp := GPUTaskResponse{
		JobID:     req.JobID,
		Status:    "failed",
		ExitCode:  -1,
		Simulated: true,
	}

	// Validate req.JobID to prevent path traversal
	if req.JobID == "" || strings.Contains(req.JobID, "/") || strings.Contains(req.JobID, "\\") || strings.Contains(req.JobID, "..") || filepath.Base(req.JobID) != req.JobID {
		resp.Status = "rejected"
		resp.Error = "invalid job_id: path traversal detected"
		resp.ExecutionMs = time.Since(start).Milliseconds()
		return resp
	}

	// Validate req.CheckpointBlob to prevent path traversal
	resolvedBlob := ""
	if req.CheckpointBlob != "" {
		absStorage, err1 := filepath.Abs(m.cfg.StorageDir)
		target := req.CheckpointBlob
		if !filepath.IsAbs(target) {
			target = filepath.Join(m.cfg.StorageDir, target)
		}
		absBlob, err2 := filepath.Abs(filepath.Clean(target))
		rel, err3 := filepath.Rel(absStorage, absBlob)
		if err1 != nil || err2 != nil || err3 != nil || strings.HasPrefix(rel, "..") || rel == ".." {
			resp.Status = "rejected"
			resp.Error = "invalid checkpoint_blob: path traversal detected"
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
		resolvedBlob = absBlob
	}

	// AssignProcess only applies when an external child worker PID is supplied via req.ProcessID.
	if req.ProcessID > 0 {
		if err := m.AssignProcess(req.ProcessID); err != nil {
			log.Printf("[GPU Manager] Warning: failed to assign process %d to sandbox: %v", req.ProcessID, err)
		}
	}

	// Pre-execution watchdog gate: refuse to launch new work while paused.
	if m.watchdog != nil {
		if st := m.watchdog.Status(); st.State != watchdog.StateRunning && st.State != watchdog.StateStopped {
			resp.Status = "preempted"
			resp.ExitCode = 0
			resp.PreemptedReason = st.LastPauseReason
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
	}

	// Enforce per-request timeout when specified.
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	m.mu.RLock()
	profile := m.profile
	m.mu.RUnlock()

	taskType := strings.ToLower(strings.TrimSpace(req.Manifest.TaskType))
	switch taskType {
	case "", "inference", "training", "train", "cuda":
	default:
		resp.Status = "rejected"
		resp.Error = fmt.Sprintf("unsupported task_type %q: expected \"inference\", \"training\", or \"train\"", req.Manifest.TaskType)
		resp.ExecutionMs = time.Since(start).Milliseconds()
		return resp
	}

	// 1. Pre-flight check: native CUDA/HIP source code analysis and rejection.
	if req.SourceCode != "" {
		report := hipify.AnalyzeCUDASource(req.SourceCode)
		if profile.Vendor != VendorNVIDIA && !report.TargetAMDSupported {
			resp.Status = "rejected"
			resp.DiagnosticMessage = fmt.Sprintf(
				"CUDA kernel incompatible with %s GPU (found %d issue(s): Warp/PTX assumptions). Export to portable ONNX capsule.",
				profile.Vendor, len(report.Issues),
			)
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
		hasONNXIntent := (taskType == "inference" && len(req.InputTensors) > 0) ||
			((taskType == "training" || taskType == "train") && len(req.Manifest.ModelArtifacts) > 0)
		if taskType == "cuda" || !hasONNXIntent {
			resp.Status = "rejected"
			resp.DiagnosticMessage = "native CUDA/HIP compilation/execution is not implemented in this prototype; use HIPIFY analysis or an ONNX capsule"
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
	} else if taskType == "cuda" {
		resp.Status = "rejected"
		resp.DiagnosticMessage = "native CUDA/HIP compilation/execution is not implemented in this prototype; use HIPIFY analysis or an ONNX capsule"
		resp.ExecutionMs = time.Since(start).Milliseconds()
		return resp
	}

	// 2. Setup ONNX session
	ckptPath := filepath.Join(m.cfg.StorageDir, "checkpoints", req.JobID, "checkpoint.ckpt")
	var initialCkpt onnx.Checkpoint

	if resolvedBlob != "" {
		loaded, err := onnx.LoadCheckpoint(resolvedBlob)
		if err != nil {
			resp.Status = "rejected"
			resp.Error = fmt.Sprintf("failed to load checkpoint: %v", err)
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
		initialCkpt = loaded
	}

	provider := "DirectML"
	if profile.CUDASupported && (m.cfg.PreferredBackend == BackendCUDA || m.cfg.PreferredBackend == "") {
		provider = "CUDA"
	} else if !profile.DirectMLSupported && !profile.CUDASupported {
		provider = "CPU"
	}

	engine := onnx.NewSessionEngine(onnx.ModelConfig{
		ExecutionProvider: provider,
		BatchSize:         req.Manifest.BatchSize,
	}, initialCkpt)

	m.mu.Lock()
	m.activeEngine = engine
	m.activeJobID = req.JobID
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.activeEngine = nil
		m.activeJobID = ""
		m.mu.Unlock()
	}()

	// 3. Dispatch based on task type
	if taskType == "inference" {
		out, err := engine.ExecuteInference(ctx, req.InputTensors)
		if err != nil {
			resp.Error = err.Error()
			resp.ExecutionMs = time.Since(start).Milliseconds()
			return resp
		}
		resp.Status = "completed"
		resp.ExitCode = 0
		resp.OutputTensors = out
		resp.ExecutionMs = time.Since(start).Milliseconds()
		return resp
	}

	// 4. Training loop execution
	totalBatches := req.Manifest.TotalBatches
	if totalBatches <= 0 {
		totalBatches = 50
	}
	ckptEvery := req.Manifest.CheckpointEvery
	if ckptEvery <= 0 {
		ckptEvery = 10
	}

	trainRes, err := engine.RunTrainingLoop(ctx, totalBatches, ckptEvery, ckptPath)
	resp.ExecutionMs = time.Since(start).Milliseconds()
	resp.ProcessedBatches = int(trainRes.TotalSteps)
	resp.Loss = trainRes.FinalLoss
	resp.CheckpointBlob = trainRes.CheckpointPath

	if trainRes.Preempted {
		resp.Status = "preempted"
		resp.PreemptedReason = trainRes.PreemptReason
		resp.ExitCode = 0
		if err != nil && trainRes.CheckpointPath == "" {
			resp.ExitCode = -1
			resp.Error = err.Error()
		}
		return resp
	}

	if err != nil {
		resp.Error = err.Error()
		return resp
	}

	resp.Status = "completed"
	resp.ExitCode = 0
	return resp
}

// Close terminates sandbox handles and background watchdog loops.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	started := m.started
	m.mu.Unlock()

	if m.watchdog != nil && started {
		m.watchdog.Stop()
	}
	if m.sandbox != nil {
		_ = m.sandbox.Close()
	}
	return nil
}
