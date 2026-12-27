//go:build windows

package gpu

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	dxgiAdapterFlagSoftware = 0x2
	dxgiErrorNotFound       = 0x887A0002

	comSlotRelease       = 2
	dxgiFactory1SlotEnum = 12 // IUnknown 0..2, IDXGIObject 3..6, IDXGIFactory 7..11, IDXGIFactory1::EnumAdapters1 = 12
	dxgiAdapter1SlotDesc = 10 // IUnknown 0..2, IDXGIObject 3..6, IDXGIAdapter 7..9, IDXGIAdapter1::GetDesc1 = 10
)

// winGUID matches Windows GUID layout for IID_IDXGIFactory1.
type winGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// iidIDXGIFactory1 is {770aae78-f26f-4dba-a829-253c83d1b387}.
var iidIDXGIFactory1 = winGUID{
	Data1: 0x770aae78,
	Data2: 0xf26f,
	Data3: 0x4dba,
	Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87},
}

// dxgiAdapterDesc1 matches Windows DXGI_ADAPTER_DESC1 struct layout on 64-bit and 32-bit targets.
type dxgiAdapterDesc1 struct {
	Description           [128]uint16
	VendorId              uint32
	DeviceId              uint32
	SubSysId              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLuid           [2]uint32
	Flags                 uint32
}

var (
	modDXGI                  = syscall.NewLazyDLL("dxgi.dll")
	procCreateDXGIFactory1   = modDXGI.NewProc("CreateDXGIFactory1")
)

type dxgiCandidate struct {
	vendor   GPUVendor
	name     string
	deviceID uint32
	vram     uint64
	score    int
	software bool
}

func vendorFromPCIID(vendorID uint32) (GPUVendor, int) {
	switch vendorID {
	case 0x10DE:
		return VendorNVIDIA, 10
	case 0x1002:
		return VendorAMD, 9
	case 0x8086:
		return VendorIntel, 5
	default:
		return VendorUnknown, 1
	}
}

type dxgiFactory1Vtbl struct {
	methods [14]uintptr
}

type dxgiFactory1 struct {
	vtbl *dxgiFactory1Vtbl
}

type dxgiAdapter1Vtbl struct {
	methods [11]uintptr
}

type dxgiAdapter1 struct {
	vtbl *dxgiAdapter1Vtbl
}

func comRelease(objPtr, releaseFn uintptr) {
	if objPtr != 0 && releaseFn != 0 {
		_, _, _ = syscall.SyscallN(releaseFn, objPtr)
	}
}

func probeDXGI() (GPUProfile, bool) {
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return GPUProfile{}, false
	}

	var factory *dxgiFactory1
	hr, _, _ := procCreateDXGIFactory1.Call(
		uintptr(unsafe.Pointer(&iidIDXGIFactory1)),
		uintptr(unsafe.Pointer(&factory)),
	)
	if int32(hr) < 0 || factory == nil || factory.vtbl == nil {
		return GPUProfile{}, false
	}
	factoryPtr := uintptr(unsafe.Pointer(factory))
	defer comRelease(factoryPtr, factory.vtbl.methods[comSlotRelease])

	enumAdapters1 := factory.vtbl.methods[dxgiFactory1SlotEnum]
	if enumAdapters1 == 0 {
		return GPUProfile{}, false
	}

	var bestHW dxgiCandidate
	hasHW := false
	var bestSW dxgiCandidate
	hasSW := false

	for idx := uint32(0); idx < 32; idx++ {
		var adapter *dxgiAdapter1
		r1, _, _ := syscall.SyscallN(
			enumAdapters1,
			factoryPtr,
			uintptr(idx),
			uintptr(unsafe.Pointer(&adapter)),
		)
		if uint32(r1) == dxgiErrorNotFound {
			break
		}
		if int32(r1) < 0 || adapter == nil || adapter.vtbl == nil {
			break
		}

		func() {
			adapterPtr := uintptr(unsafe.Pointer(adapter))
			defer comRelease(adapterPtr, adapter.vtbl.methods[comSlotRelease])

			getDesc1 := adapter.vtbl.methods[dxgiAdapter1SlotDesc]
			if getDesc1 == 0 {
				return
			}

			var desc dxgiAdapterDesc1
			dr, _, _ := syscall.SyscallN(getDesc1, adapterPtr, uintptr(unsafe.Pointer(&desc)))
			if int32(dr) < 0 {
				return
			}

			vendor, score := vendorFromPCIID(desc.VendorId)
			name := strings.TrimSpace(syscall.UTF16ToString(desc.Description[:]))
			if name == "" {
				name = "Unknown Graphics Device"
			}
			isSW := (desc.Flags & dxgiAdapterFlagSoftware) != 0
			cand := dxgiCandidate{
				vendor:   vendor,
				name:     name,
				deviceID: desc.DeviceId,
				vram:     uint64(desc.DedicatedVideoMemory),
				score:    score,
				software: isSW,
			}

			if isSW {
				if !hasSW || cand.score > bestSW.score || (cand.score == bestSW.score && cand.vram > bestSW.vram) {
					bestSW = cand
					hasSW = true
				}
				return
			}
			if !hasHW || cand.score > bestHW.score || (cand.score == bestHW.score && cand.vram > bestHW.vram) {
				bestHW = cand
				hasHW = true
			}
		}()
	}

	var chosen dxgiCandidate
	switch {
	case hasHW:
		chosen = bestHW
	case hasSW:
		chosen = bestSW
	default:
		return GPUProfile{}, false
	}

	return GPUProfile{
		Vendor:         chosen.vendor,
		DeviceName:     chosen.name,
		DeviceID:       chosen.deviceID,
		TotalVRAMBytes: chosen.vram,
	}, true
}

func probePowerShellWMI(ctx context.Context, profile *GPUProfile) {
	psCmd := `Get-CimInstance Win32_VideoController | ForEach-Object { "$($_.Name)|$($_.AdapterRAM)|$($_.DriverVersion)|$($_.PNPDeviceID)" }`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	out, err := cmd.Output()
	if err != nil {
		return
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var bestScore int
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		ramBytes, _ := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
		driverVer := strings.TrimSpace(parts[2])
		pnpID := strings.ToUpper(strings.TrimSpace(parts[3]))

		vendor := VendorUnknown
		score := 1
		if strings.Contains(pnpID, "VEN_10DE") || strings.Contains(strings.ToUpper(name), "NVIDIA") {
			vendor = VendorNVIDIA
			score = 10
		} else if strings.Contains(pnpID, "VEN_1002") || strings.Contains(strings.ToUpper(name), "AMD") || strings.Contains(strings.ToUpper(name), "RADEON") {
			vendor = VendorAMD
			score = 9
		} else if strings.Contains(pnpID, "VEN_8086") || strings.Contains(strings.ToUpper(name), "INTEL") {
			vendor = VendorIntel
			score = 5
		}

		if score > bestScore || (score == bestScore && ramBytes > profile.TotalVRAMBytes) {
			bestScore = score
			profile.Vendor = vendor
			profile.DeviceName = name
			profile.TotalVRAMBytes = ramBytes
			profile.DriverVersion = driverVer
		}
	}
}

// ProbeHardware discovers GPU adapters, VRAM, and supported compute backends on Windows.
func ProbeHardware(ctx context.Context) (GPUProfile, error) {
	profile := GPUProfile{
		Vendor:            VendorUnknown,
		DeviceName:        "Unknown Graphics Device",
		SupportedBackends: []ExecutionBackend{BackendCPU},
		Timestamp:         time.Now(),
	}

	// 1. Detect DirectML support in Windows (directml.dll in System32)
	dmlDLL, err := syscall.LoadLibrary("directml.dll")
	if err == nil {
		profile.DirectMLSupported = true
		profile.SupportedBackends = append(profile.SupportedBackends, BackendDirectML)
		_ = syscall.FreeLibrary(dmlDLL)
	}

	// 2. Detect CUDA support in Windows (nvcuda.dll in System32)
	cudaDLL, err := syscall.LoadLibrary("nvcuda.dll")
	if err == nil {
		profile.CUDASupported = true
		profile.SupportedBackends = append(profile.SupportedBackends, BackendCUDA)
		_ = syscall.FreeLibrary(cudaDLL)
	}

	// 3. Primary adapter probe: pure-Go COM vtable calls into dxgi.dll for exact 64-bit VRAM.
	// Fall back to PowerShell Win32_VideoController only if DXGI fails or returns no adapters.
	if dxgiProf, ok := probeDXGI(); ok {
		profile.Vendor = dxgiProf.Vendor
		profile.DeviceName = dxgiProf.DeviceName
		profile.DeviceID = dxgiProf.DeviceID
		profile.TotalVRAMBytes = dxgiProf.TotalVRAMBytes
	} else {
		probePowerShellWMI(ctx, &profile)
	}

	// 4. For NVIDIA adapters, enrich real-time free VRAM, temperature, power draw, and driver version via nvidia-smi.
	gotLiveFreeVRAM := false
	if profile.Vendor == VendorNVIDIA {
		smiCmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=memory.total,memory.free,temperature.gpu,power.draw,driver_version", "--format=csv,noheader,nounits")
		smiOut, smiErr := smiCmd.Output()
		if smiErr == nil {
			if metrics, ok := parseNvidiaSMIWindows(string(smiOut)); ok {
				if metrics.totalMB > 0 {
					profile.TotalVRAMBytes = metrics.totalMB * 1024 * 1024
					profile.AvailableVRAMBytes = metrics.freeMB * 1024 * 1024
					gotLiveFreeVRAM = true
				}
				profile.TemperatureC = metrics.tempC
				profile.PowerUsageW = metrics.powerW
				if metrics.driverVersion != "" {
					profile.DriverVersion = metrics.driverVersion
				}
			}
		}
	}

	if !gotLiveFreeVRAM && profile.AvailableVRAMBytes == 0 && profile.TotalVRAMBytes > 0 {
		// Conservative estimate if real-time query isn't available
		profile.AvailableVRAMBytes = (profile.TotalVRAMBytes * 80) / 100
	}

	return profile, nil
}
