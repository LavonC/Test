package gpu

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unicompute/obj1/pkg/gpu/onnx"
)

func TestProbeHardware(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	profile, err := ProbeHardware(ctx)
	if err != nil {
		t.Fatalf("ProbeHardware failed: %v", err)
	}

	t.Logf("Discovered GPU Profile: Vendor=%s, Device=%s, VRAM=%d MB, DirectML=%v, CUDA=%v, Backends=%v",
		profile.Vendor, profile.DeviceName, profile.TotalVRAMBytes/(1024*1024),
		profile.DirectMLSupported, profile.CUDASupported, profile.SupportedBackends)

	if len(profile.SupportedBackends) == 0 {
		t.Errorf("Expected at least one supported backend (even CPU fallback)")
	}
}

func TestExecuteTask_PathTraversalRejection(t *testing.T) {
	mgr, err := NewManager(ManagerConfig{
		StorageDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()

	// 1. Invalid JobIDs with path traversal
	badJobIDs := []string{"", "../escaped", "subdir/job1", "subdir\\job2", ".."}
	for _, id := range badJobIDs {
		resp := mgr.ExecuteTask(ctx, GPUTaskRequest{
			JobID: id,
		})
		if resp.Status != "rejected" {
			t.Errorf("expected JobID %q to be rejected, got status %q", id, resp.Status)
		}
	}

	// 2. Invalid CheckpointBlob with path traversal
	resp := mgr.ExecuteTask(ctx, GPUTaskRequest{
		JobID:          "valid-job",
		CheckpointBlob: "../outside.ckpt",
	})
	if resp.Status != "rejected" {
		t.Errorf("expected path traversal in CheckpointBlob to be rejected, got %q", resp.Status)
	}
}

func TestExecuteTask_RelativeCheckpointBlob(t *testing.T) {
	storageDir := t.TempDir()
	mgr, err := NewManager(ManagerConfig{
		StorageDir: storageDir,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()

	// 1. Valid relative path inside StorageDir pointing to a real checkpoint must be accepted
	ckptRel := filepath.Join("checkpoints", "job1.bin")
	ckptAbs := filepath.Join(storageDir, ckptRel)
	if _, err := onnx.SaveCheckpoint(onnx.Checkpoint{
		JobID:   "job1",
		Step:    3,
		Epoch:   1,
		Loss:    1.25,
		Weights: map[string][]float32{"w": {0.1, 0.2}},
	}, ckptAbs); err != nil {
		t.Fatalf("SaveCheckpoint failed: %v", err)
	}

	respValid := mgr.ExecuteTask(ctx, GPUTaskRequest{
		JobID:          "valid-job-rel",
		CheckpointBlob: ckptRel,
		Manifest: TaskCapsuleManifest{
			TaskType:        "training",
			TotalBatches:    2,
			CheckpointEvery: 2,
		},
	})
	if respValid.Status == "rejected" {
		t.Errorf("expected relative path inside StorageDir to be accepted, got rejected: %v", respValid.Error)
	}
	if respValid.ProcessedBatches != 5 {
		t.Errorf("expected resumed step 3 + 2 = 5, got %d", respValid.ProcessedBatches)
	}

	// 2. Missing checkpoint file must be rejected instead of silently starting at step 0
	respMissing := mgr.ExecuteTask(ctx, GPUTaskRequest{
		JobID:          "missing-ckpt-job",
		CheckpointBlob: "checkpoints/does-not-exist.ckpt",
	})
	if respMissing.Status != "rejected" {
		t.Errorf("expected missing CheckpointBlob to be rejected, got: %s", respMissing.Status)
	}

	// 3. Traversal ../escape.bin must be rejected
	respEscape := mgr.ExecuteTask(ctx, GPUTaskRequest{
		JobID:          "valid-job-rel",
		CheckpointBlob: "../escape.bin",
	})
	if respEscape.Status != "rejected" {
		t.Errorf("expected ../escape.bin to be rejected, got: %s", respEscape.Status)
	}
}

func TestExecuteTask_TamperedCheckpointRejected(t *testing.T) {
	storageDir := t.TempDir()
	mgr, err := NewManager(ManagerConfig{
		StorageDir: storageDir,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	ckptRel := filepath.Join("checkpoints", "tampered.ckpt")
	ckptAbs := filepath.Join(storageDir, ckptRel)
	if _, err := onnx.SaveCheckpoint(onnx.Checkpoint{
		JobID:   "tampered",
		Step:    10,
		Loss:    0.5,
		Weights: map[string][]float32{"w": {1.0}},
	}, ckptAbs); err != nil {
		t.Fatalf("SaveCheckpoint failed: %v", err)
	}

	raw, err := os.ReadFile(ckptAbs)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	corrupted := strings.Replace(string(raw), `"step": 10`, `"step": 999`, 1)
	if err := os.WriteFile(ckptAbs, []byte(corrupted), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	resp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID:          "resume-tampered",
		CheckpointBlob: ckptRel,
	})
	if resp.Status != "rejected" {
		t.Fatalf("expected tampered checkpoint to be rejected, got status %q", resp.Status)
	}
	if !strings.Contains(resp.Error, "failed to load checkpoint") {
		t.Fatalf("expected checkpoint load error message, got %q", resp.Error)
	}
}

func TestExecuteTask_RejectsNativeCUDASourceInsteadOfFakingSGD(t *testing.T) {
	mgr, err := NewManager(ManagerConfig{
		StorageDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	// Even on an NVIDIA host with portable CUDA source, do NOT fake execution via SGD loop.
	mgr.mu.Lock()
	mgr.profile.Vendor = VendorNVIDIA
	mgr.mu.Unlock()

	resp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID:      "cuda-job",
		SourceCode: `__global__ void add(float *a, float *b) { int i = threadIdx.x; a[i] += b[i]; }`,
		Manifest: TaskCapsuleManifest{
			TaskType:     "cuda",
			TotalBatches: 10,
		},
	})
	if resp.Status != "rejected" {
		t.Fatalf("expected CUDA source task to be rejected, got %q", resp.Status)
	}
	if !strings.Contains(resp.DiagnosticMessage, "native CUDA/HIP compilation/execution is not implemented") {
		t.Fatalf("unexpected diagnostic message: %q", resp.DiagnosticMessage)
	}

	// Also reject valid CUDA source with empty TaskType (no ONNX intent).
	resp2 := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID:      "cuda-job-2",
		SourceCode: `__global__ void noop() {}`,
	})
	if resp2.Status != "rejected" {
		t.Fatalf("expected CUDA source without ONNX intent to be rejected, got %q", resp2.Status)
	}
}

func TestManager_ProfileTTLRefreshConcurrent(t *testing.T) {
	mgr, err := NewManager(ManagerConfig{
		StorageDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	// Force stale timestamp so concurrent Profile() calls trigger at most one refresh safely.
	staleTime := time.Now().Add(-10 * time.Second)
	mgr.mu.Lock()
	mgr.profile.Timestamp = staleTime
	mgr.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := mgr.Profile()
			if len(p.SupportedBackends) == 0 {
				t.Errorf("expected supported backends in refreshed profile")
			}
		}()
	}
	wg.Wait()

	if refreshed := mgr.Profile(); !refreshed.Timestamp.After(staleTime) {
		t.Fatalf("expected TTL refresh to advance profile timestamp past %v, got %v", staleTime, refreshed.Timestamp)
	}
}

func TestExecuteTask_EnforcesTimeoutSeconds(t *testing.T) {
	mgr, err := NewManager(ManagerConfig{
		StorageDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	start := time.Now()
	resp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID:          "timeout-job",
		TimeoutSeconds: 1,
		Manifest: TaskCapsuleManifest{
			TaskType:        "training",
			TotalBatches:    2000, // ~4s at 2ms/batch
			CheckpointEvery: 500,
		},
	})
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("expected TimeoutSeconds=1 to stop execution promptly, took %v", elapsed)
	}
	if resp.Status != "preempted" {
		t.Fatalf("expected preempted status on timeout, got %q (err=%q)", resp.Status, resp.Error)
	}
	if !strings.Contains(resp.PreemptedReason, "deadline exceeded") {
		t.Fatalf("expected deadline exceeded reason, got %q", resp.PreemptedReason)
	}
}

func TestProbeParsers(t *testing.T) {
	t.Run("nvidia-smi windows multi-GPU picks highest VRAM", func(t *testing.T) {
		out := "4096, 3000, 45, 25.5\n24576, 20000, 62, 180.2\n8192, 7000, 50, 40.0\n"
		m, ok := parseNvidiaSMIWindows(out)
		if !ok {
			t.Fatal("expected parse success")
		}
		if m.totalMB != 24576 || m.freeMB != 20000 || m.tempC != 62 || m.powerW != 180.2 {
			t.Fatalf("unexpected metrics: %+v", m)
		}
	})

	t.Run("nvidia-smi windows 5-column parses driver_version", func(t *testing.T) {
		out := "8192, 6000, 55, 65.0, 560.94\n4096, 3000, 45, 25.5, [N/A]\n"
		m, ok := parseNvidiaSMIWindows(out)
		if !ok {
			t.Fatal("expected parse success")
		}
		if m.totalMB != 8192 || m.freeMB != 6000 || m.tempC != 55 || m.powerW != 65.0 || m.driverVersion != "560.94" {
			t.Fatalf("unexpected 5-column metrics: %+v", m)
		}
	})

	t.Run("nvidia-smi windows handles [N/A] and blank lines", func(t *testing.T) {
		out := "\n[N/A], [N/A], [N/A], [N/A]\n6141, 0, [N/A], [N/A]\n\n"
		m, ok := parseNvidiaSMIWindows(out)
		if !ok {
			t.Fatal("expected parse success")
		}
		if m.totalMB != 6141 || m.freeMB != 0 || m.tempC != 0 || m.powerW != 0 {
			t.Fatalf("unexpected metrics: %+v", m)
		}
	})

	t.Run("nvidia-smi linux multi-GPU picks highest VRAM", func(t *testing.T) {
		out := "NVIDIA T4, 15360, 14000, 535.104, 41\nNVIDIA A100, 81920, 80000, 535.104, 38\n"
		m, ok := parseNvidiaSMILinux(out)
		if !ok {
			t.Fatal("expected parse success")
		}
		if m.name != "NVIDIA A100" || m.totalMB != 81920 || m.freeMB != 80000 || m.driverVersion != "535.104" || m.tempC != 38 {
			t.Fatalf("unexpected metrics: %+v", m)
		}
	})

	t.Run("rocm-smi JSON picks highest VRAM card and ignores system", func(t *testing.T) {
		data := []byte(`{
			"system": {
				"Driver version": "9.9.9"
			},
			"card0": {
				"Card Series": "Radeon RX 7600",
				"VRAM Total Memory (B)": 8589934592,
				"VRAM Total Used Memory (B)": 536870912,
				"Temperature (Sensor junction) (C)": 70.0,
				"Temperature (Sensor edge) (C)": 44.0
			},
			"card1": {
				"Card Series": "Instinct MI250X",
				"VRAM Total Memory (B)": "68702699520",
				"VRAM Total Used Memory (B)": "1048576",
				"Temperature (Sensor junction) (C)": "39.5",
				"Temperature (Sensor edge) (C)": "35.0",
				"Driver version": "6.2.4"
			}
		}`)
		m, ok := parseROCmSMIJSON(data)
		if !ok {
			t.Fatal("expected parse success")
		}
		if m.name != "Instinct MI250X" || m.totalBytes != 68702699520 || m.usedBytes != 1048576 || m.tempC != 35.0 || m.driverVersion != "6.2.4" {
			t.Fatalf("unexpected rocm metrics: %+v", m)
		}
		if _, ok := parseROCmSMIJSON([]byte(`{}`)); ok {
			t.Fatal("expected false on empty rocm-smi JSON")
		}
	})

	t.Run("DRM sysfs VRAM fallback", func(t *testing.T) {
		drm := t.TempDir()
		c0 := filepath.Join(drm, "card0", "device")
		c1 := filepath.Join(drm, "card1", "device")
		if err := os.MkdirAll(c0, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(c1, 0755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(c0, "vendor"), []byte("0x8086\n"), 0644)
		_ = os.WriteFile(filepath.Join(c0, "mem_info_vram_total"), []byte("1000000000\n"), 0644)
		_ = os.WriteFile(filepath.Join(c0, "mem_info_vram_used"), []byte("100000000\n"), 0644)
		_ = os.WriteFile(filepath.Join(c1, "vendor"), []byte("0x1002\n"), 0644)
		_ = os.WriteFile(filepath.Join(c1, "mem_info_vram_total"), []byte("16000000000\n"), 0644)
		_ = os.WriteFile(filepath.Join(c1, "mem_info_vram_used"), []byte("2000000000\n"), 0644)

		total, avail, ok := readDRMVRAM(drm, true)
		if !ok || total != 16000000000 || avail != 14000000000 {
			t.Fatalf("unexpected DRM VRAM: ok=%v total=%d avail=%d", ok, total, avail)
		}
	})
}

func TestExecuteTask_RelativeCheckpointResumeFromDifferentCWD(t *testing.T) {
	storageDir := t.TempDir()
	otherCWD := t.TempDir()

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(otherCWD); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	ckptRel := filepath.Join("checkpoints", "prev-job", "checkpoint.ckpt")
	ckptAbs := filepath.Join(storageDir, ckptRel)
	_, err = onnx.SaveCheckpoint(onnx.Checkpoint{
		JobID:        "prev-job",
		Step:         42,
		Epoch:        3,
		Loss:         0.25,
		LearningRate: 0.001,
		Weights: map[string][]float32{
			"w1": {0.5, -0.25},
		},
	}, ckptAbs)
	if err != nil {
		t.Fatalf("SaveCheckpoint failed: %v", err)
	}

	mgr, err := NewManager(ManagerConfig{
		StorageDir: storageDir,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	resp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID:          "resumed-job",
		CheckpointBlob: ckptRel,
		Manifest: TaskCapsuleManifest{
			TaskType:        "train",
			TotalBatches:    5,
			CheckpointEvery: 5,
		},
	})
	if resp.Status != "completed" {
		t.Fatalf("expected completed status, got %q (err: %s)", resp.Status, resp.Error)
	}
	if resp.ProcessedBatches != 47 {
		t.Fatalf("expected checkpoint resume from step 42 + 5 batches = 47, got %d", resp.ProcessedBatches)
	}
}

func TestExecuteTask_TaskTypeAllowlistAndPreemptFlushFailure(t *testing.T) {
	storageDir := t.TempDir()
	mgr, err := NewManager(ManagerConfig{
		StorageDir: storageDir,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Close()

	// 1. Unknown task_type is rejected explicitly.
	badResp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID: "bad-type-job",
		Manifest: TaskCapsuleManifest{
			TaskType: "bogus",
		},
	})
	if badResp.Status != "rejected" || !strings.Contains(badResp.Error, "unsupported task_type") {
		t.Fatalf("expected unsupported task_type rejection, got: %+v", badResp)
	}

	// 2. task_type "cuda" without SourceCode is still rejected with diagnostic message.
	cudaResp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID: "cuda-no-src",
		Manifest: TaskCapsuleManifest{
			TaskType: "cuda",
		},
	})
	if cudaResp.Status != "rejected" || !strings.Contains(cudaResp.DiagnosticMessage, "native CUDA/HIP compilation/execution is not implemented") {
		t.Fatalf("expected cuda rejection diagnostic, got: %+v", cudaResp)
	}

	// 3. Preemption where checkpoint flush fails sets ExitCode = -1 and non-empty Error.
	blockerPath := filepath.Join(storageDir, "checkpoints", "preempt-flush-fail")
	if err := os.MkdirAll(filepath.Dir(blockerPath), 0755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	if err := os.WriteFile(blockerPath, []byte("not-a-directory"), 0644); err != nil {
		t.Fatalf("WriteFile blocker failed: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	failResp := mgr.ExecuteTask(canceledCtx, GPUTaskRequest{
		JobID: "preempt-flush-fail",
		Manifest: TaskCapsuleManifest{
			TaskType:     "training",
			TotalBatches: 10,
		},
	})
	if failResp.Status != "preempted" || failResp.ExitCode != -1 || failResp.Error == "" || failResp.CheckpointBlob != "" {
		t.Fatalf("expected preempted ExitCode=-1 with error and empty checkpoint on flush failure, got: %+v", failResp)
	}
}

