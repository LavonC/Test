//go:build windows

package gpu

import (
	"context"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/unicompute/obj1/pkg/gpu/watchdog"
)

func TestDXGIAdapterDesc1Layout(t *testing.T) {
	var desc dxgiAdapterDesc1
	ptrSize := unsafe.Sizeof(uintptr(0))

	if off := unsafe.Offsetof(desc.Description); off != 0 {
		t.Fatalf("Description offset = %d, want 0", off)
	}
	if off := unsafe.Offsetof(desc.VendorId); off != 256 {
		t.Fatalf("VendorId offset = %d, want 256", off)
	}
	if off := unsafe.Offsetof(desc.DeviceId); off != 260 {
		t.Fatalf("DeviceId offset = %d, want 260", off)
	}
	if off := unsafe.Offsetof(desc.SubSysId); off != 264 {
		t.Fatalf("SubSysId offset = %d, want 264", off)
	}
	if off := unsafe.Offsetof(desc.Revision); off != 268 {
		t.Fatalf("Revision offset = %d, want 268", off)
	}
	if off := unsafe.Offsetof(desc.DedicatedVideoMemory); off != 272 {
		t.Fatalf("DedicatedVideoMemory offset = %d, want 272", off)
	}
	if off := unsafe.Offsetof(desc.DedicatedSystemMemory); off != 272+ptrSize {
		t.Fatalf("DedicatedSystemMemory offset = %d, want %d", off, 272+ptrSize)
	}
	if off := unsafe.Offsetof(desc.SharedSystemMemory); off != 272+2*ptrSize {
		t.Fatalf("SharedSystemMemory offset = %d, want %d", off, 272+2*ptrSize)
	}
	if off := unsafe.Offsetof(desc.AdapterLuid); off != 272+3*ptrSize {
		t.Fatalf("AdapterLuid offset = %d, want %d", off, 272+3*ptrSize)
	}
	if off := unsafe.Offsetof(desc.Flags); off != 280+3*ptrSize {
		t.Fatalf("Flags offset = %d, want %d", off, 280+3*ptrSize)
	}
	wantSize := 312
	if ptrSize == 4 {
		wantSize = 296
	}
	if got := int(unsafe.Sizeof(desc)); got != wantSize {
		t.Fatalf("dxgiAdapterDesc1 size = %d, want %d (ptrSize=%d)", got, wantSize, ptrSize)
	}
}

func TestProbeDXGI_Direct(t *testing.T) {
	prof, ok := probeDXGI()
	if !ok {
		t.Skip("no DXGI adapter available in this environment")
	}
	t.Logf("DXGI adapter: Vendor=%s Name=%q DeviceID=0x%X VRAM=%d bytes (%d MiB)",
		prof.Vendor, prof.DeviceName, prof.DeviceID, prof.TotalVRAMBytes, prof.TotalVRAMBytes/(1024*1024))
	if prof.DeviceName == "" {
		t.Fatalf("expected non-empty DXGI adapter name")
	}
}

func TestExecuteTask_PreExecutionWatchdogGate(t *testing.T) {
	mgr, err := NewManager(ManagerConfig{
		StorageDir:          t.TempDir(),
		WatchdogInterval:    10 * time.Millisecond,
		UserActiveThreshold: 50 * 24 * time.Hour, // Exceeds uint32 GetTickCount64 wrap (~49.7d) so user is always active.
		IgnoreBattery:       true,
		IgnoreUserActivity:  false,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mgr.Start()
	defer mgr.Close()

	deadline := time.Now().Add(2 * time.Second)
	var st watchdog.Status
	for time.Now().Before(deadline) {
		st = mgr.WatchdogStatus()
		if st.State == watchdog.StatePausedUserActive {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st.State != watchdog.StatePausedUserActive {
		t.Fatalf("expected watchdog to enter StatePausedUserActive, got %q", st.State)
	}

	resp := mgr.ExecuteTask(context.Background(), GPUTaskRequest{
		JobID: "blocked-by-watchdog",
		Manifest: TaskCapsuleManifest{
			TaskType:     "training",
			TotalBatches: 5,
		},
	})
	if resp.Status != "preempted" {
		t.Fatalf("expected status 'preempted' when watchdog is paused, got %q (err=%q)", resp.Status, resp.Error)
	}
	if !strings.Contains(resp.PreemptedReason, "input detected") {
		t.Fatalf("expected pause reason in PreemptedReason, got %q", resp.PreemptedReason)
	}
	if resp.ProcessedBatches != 0 {
		t.Fatalf("expected 0 processed batches when gated by watchdog, got %d", resp.ProcessedBatches)
	}
}
