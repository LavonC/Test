package gpu

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type nvidiaSMIMetrics struct {
	name          string
	totalMB       uint64
	freeMB        uint64
	driverVersion string
	tempC         float64
	powerW        float64
}

// parseNvidiaSMIWindows parses multi-line output from:
// nvidia-smi --query-gpu=memory.total,memory.free,temperature.gpu,power.draw,driver_version --format=csv,noheader,nounits
// It splits on newlines first and picks the GPU with the largest total VRAM.
func parseNvidiaSMIWindows(stdout string) (nvidiaSMIMetrics, bool) {
	var best nvidiaSMIMetrics
	found := false

	for rawLine := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 2 {
			continue
		}
		totalMB, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil {
			continue
		}
		freeMB, _ := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
		var tempC, powerW float64
		var driverVersion string
		if len(parts) >= 3 {
			tempC, _ = strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
		}
		if len(parts) >= 4 {
			powerW, _ = strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
		}
		if len(parts) >= 5 {
			dv := strings.TrimSpace(parts[4])
			if dv != "" && !strings.EqualFold(dv, "[N/A]") && !strings.EqualFold(dv, "N/A") {
				driverVersion = dv
			}
		}
		if !found || totalMB > best.totalMB {
			best = nvidiaSMIMetrics{
				totalMB:       totalMB,
				freeMB:        freeMB,
				driverVersion: driverVersion,
				tempC:         tempC,
				powerW:        powerW,
			}
			found = true
		}
	}
	return best, found
}

// parseNvidiaSMILinux parses multi-line output from:
// nvidia-smi --query-gpu=name,memory.total,memory.free,driver_version,temperature.gpu --format=csv,noheader,nounits
// It splits on newlines first and picks the GPU with the largest total VRAM.
func parseNvidiaSMILinux(stdout string) (nvidiaSMIMetrics, bool) {
	var best nvidiaSMIMetrics
	found := false

	for rawLine := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 4 {
			continue
		}
		totalMB, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			continue
		}
		freeMB, _ := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
		var tempC float64
		if len(parts) >= 5 {
			tempC, _ = strconv.ParseFloat(strings.TrimSpace(parts[4]), 64)
		}
		if !found || totalMB > best.totalMB {
			best = nvidiaSMIMetrics{
				name:          strings.TrimSpace(parts[0]),
				totalMB:       totalMB,
				freeMB:        freeMB,
				driverVersion: strings.TrimSpace(parts[3]),
				tempC:         tempC,
			}
			found = true
		}
	}
	return best, found
}

type rocmSMIMetrics struct {
	name          string
	totalBytes    uint64
	usedBytes     uint64
	tempC         float64
	driverVersion string
}

// parseROCmSMIJSON parses output from:
// rocm-smi --showproductname --showmeminfo vram --showtemp --json
// and picks the card with the largest total VRAM.
func parseROCmSMIJSON(data []byte) (rocmSMIMetrics, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return rocmSMIMetrics{}, false
	}

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var best rocmSMIMetrics
	found := false

	for _, key := range keys {
		lowerKey := strings.ToLower(key)
		if lowerKey == "system" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(raw[key], &fields); err != nil {
			continue
		}

		var m rocmSMIMetrics
		var edgeTemp, junctionTemp, memTemp, otherTemp float64
		var hasEdge, hasJunction, hasMem, hasOther bool
		fieldKeys := make([]string, 0, len(fields))
		for k := range fields {
			fieldKeys = append(fieldKeys, k)
		}
		sort.Strings(fieldKeys)

		for _, k := range fieldKeys {
			v := fields[k]
			lk := strings.ToLower(strings.TrimSpace(k))
			switch {
			case m.name == "" && (lk == "card series" || lk == "device name" || lk == "product name" || lk == "card model"):
				if s := strings.TrimSpace(jsonAnyString(v)); s != "" {
					m.name = s
				}
			case strings.Contains(lk, "vram total memory"):
				if n, ok := jsonAnyUint64(v); ok {
					m.totalBytes = n
				}
			case strings.Contains(lk, "vram total used memory") || strings.Contains(lk, "vram used"):
				if n, ok := jsonAnyUint64(v); ok {
					m.usedBytes = n
				}
			case strings.Contains(lk, "temperature"):
				if f, ok := jsonAnyFloat64(v); ok {
					switch {
					case !hasEdge && strings.Contains(lk, "edge"):
						edgeTemp, hasEdge = f, true
					case !hasJunction && strings.Contains(lk, "junction"):
						junctionTemp, hasJunction = f, true
					case !hasMem && strings.Contains(lk, "mem"):
						memTemp, hasMem = f, true
					case !hasOther:
						otherTemp, hasOther = f, true
					}
				}
			case m.driverVersion == "" && strings.Contains(lk, "driver version"):
				m.driverVersion = strings.TrimSpace(jsonAnyString(v))
			}
		}

		switch {
		case hasEdge:
			m.tempC = edgeTemp
		case hasJunction:
			m.tempC = junctionTemp
		case hasMem:
			m.tempC = memTemp
		case hasOther:
			m.tempC = otherTemp
		}

		if m.name != "" || m.totalBytes > 0 || m.tempC > 0 {
			if !found || m.totalBytes > best.totalBytes {
				best = m
				found = true
			}
		}
	}

	return best, found
}

func jsonAnyString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return ""
	}
}

func jsonAnyUint64(v any) (uint64, bool) {
	switch t := v.(type) {
	case float64:
		if t < 0 {
			return 0, false
		}
		return uint64(t), true
	case string:
		s := strings.TrimSpace(t)
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			f, ferr := strconv.ParseFloat(s, 64)
			if ferr != nil || f < 0 {
				return 0, false
			}
			return uint64(f), true
		}
		return n, true
	default:
		return 0, false
	}
}

func jsonAnyFloat64(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// readDRMVRAM reads /sys/class/drm/card*/device/mem_info_vram_total and mem_info_vram_used.
// If requireAMDVendor is true, only cards with vendor == 0x1002 are considered.
func readDRMVRAM(drmBaseDir string, requireAMDVendor bool) (totalBytes, availBytes uint64, ok bool) {
	matches, err := filepath.Glob(filepath.Join(drmBaseDir, "card*", "device", "mem_info_vram_total"))
	if err != nil || len(matches) == 0 {
		return 0, 0, false
	}
	sort.Strings(matches)

	for _, totalPath := range matches {
		devDir := filepath.Dir(totalPath)
		if requireAMDVendor {
			vendorBytes, vErr := os.ReadFile(filepath.Join(devDir, "vendor"))
			if vErr != nil || !strings.EqualFold(strings.TrimSpace(string(vendorBytes)), "0x1002") {
				continue
			}
		}
		totalData, tErr := os.ReadFile(totalPath)
		if tErr != nil {
			continue
		}
		tBytes, pErr := strconv.ParseUint(strings.TrimSpace(string(totalData)), 10, 64)
		if pErr != nil || tBytes == 0 {
			continue
		}
		var usedBytes uint64
		if usedData, uErr := os.ReadFile(filepath.Join(devDir, "mem_info_vram_used")); uErr == nil {
			usedBytes, _ = strconv.ParseUint(strings.TrimSpace(string(usedData)), 10, 64)
		}
		var aBytes uint64
		if tBytes > usedBytes {
			aBytes = tBytes - usedBytes
		}
		if !ok || tBytes > totalBytes {
			totalBytes = tBytes
			availBytes = aBytes
			ok = true
		}
	}
	return totalBytes, availBytes, ok
}
