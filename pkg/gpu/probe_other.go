//go:build !windows

package gpu

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// ProbeHardware discovers GPU adapters, VRAM, and supported compute backends on Linux/Unix.
func ProbeHardware(ctx context.Context) (GPUProfile, error) {
	profile := GPUProfile{
		Vendor:            VendorUnknown,
		DeviceName:        "Generic Compute Device",
		SupportedBackends: []ExecutionBackend{BackendCPU},
		Timestamp:         time.Now(),
	}

	// 1. Check for NVIDIA via nvidia-smi (split lines first, pick highest-VRAM GPU)
	smiCmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,memory.total,memory.free,driver_version,temperature.gpu", "--format=csv,noheader,nounits")
	smiOut, err := smiCmd.Output()
	if err == nil {
		if metrics, ok := parseNvidiaSMILinux(string(smiOut)); ok {
			profile.Vendor = VendorNVIDIA
			profile.DeviceName = metrics.name
			profile.TotalVRAMBytes = metrics.totalMB * 1024 * 1024
			profile.AvailableVRAMBytes = metrics.freeMB * 1024 * 1024
			profile.DriverVersion = metrics.driverVersion
			profile.TemperatureC = metrics.tempC
			profile.CUDASupported = true
			profile.SupportedBackends = append(profile.SupportedBackends, BackendCUDA)
			return profile, nil
		}
	}

	// 2. Check for AMD via rocm-smi JSON output, falling back to /sys/class/drm VRAM files
	rocmCmd := exec.CommandContext(ctx, "rocm-smi", "--showproductname", "--showmeminfo", "vram", "--showtemp", "--json")
	rocmOut, rErr := rocmCmd.Output()
	if rErr == nil {
		metrics, parsedOK := parseROCmSMIJSON(rocmOut)
		var drmTotal, drmAvail uint64
		var drmOK bool
		if !parsedOK || metrics.totalBytes == 0 {
			drmTotal, drmAvail, drmOK = readDRMVRAM("/sys/class/drm", true)
		}
		if parsedOK || drmOK || strings.Contains(string(rocmOut), "Radeon") || strings.Contains(string(rocmOut), "AMD") {
			profile.Vendor = VendorAMD
			profile.DeviceName = "AMD ROCm Compatible Device"
			profile.SupportedBackends = append(profile.SupportedBackends, BackendROCm)
			if parsedOK {
				if metrics.name != "" {
					profile.DeviceName = metrics.name
				}
				if metrics.totalBytes > 0 {
					profile.TotalVRAMBytes = metrics.totalBytes
					if metrics.totalBytes > metrics.usedBytes {
						profile.AvailableVRAMBytes = metrics.totalBytes - metrics.usedBytes
					}
				}
				profile.TemperatureC = metrics.tempC
				profile.DriverVersion = metrics.driverVersion
			} else if strings.Contains(string(rocmOut), "Radeon") {
				profile.DeviceName = "AMD Radeon GPU"
			}
			if profile.TotalVRAMBytes == 0 && drmOK {
				profile.TotalVRAMBytes = drmTotal
				profile.AvailableVRAMBytes = drmAvail
			}
			return profile, nil
		}
	}

	// 3. Fallback: inspect /sys/class/drm for AMD GPUs (vendor 0x1002) if rocm-smi is unavailable
	if total, avail, ok := readDRMVRAM("/sys/class/drm", true); ok {
		profile.Vendor = VendorAMD
		profile.DeviceName = "AMD GPU (DRM)"
		profile.TotalVRAMBytes = total
		profile.AvailableVRAMBytes = avail
		profile.SupportedBackends = append(profile.SupportedBackends, BackendROCm)
		return profile, nil
	}

	return profile, nil
}
