//go:build windows

package watchdog

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	modKernel32              = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemPowerStatus = modKernel32.NewProc("GetSystemPowerStatus")
	procGetTickCount64       = modKernel32.NewProc("GetTickCount64")

	modUser32            = syscall.NewLazyDLL("user32.dll")
	procGetLastInputInfo = modUser32.NewProc("GetLastInputInfo")
)

type systemPowerStatus struct {
	ACLineStatus        byte // 0 = Offline (battery), 1 = Online (AC power), 255 = Unknown
	BatteryFlag         byte
	BatteryLifePercent  byte // 0-100 or 255
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

type platformState struct{}

func isInputTelemetrySupported() bool {
	return true
}

// Start begins the 50 ms polling loop on Windows.
func (w *Watchdog) Start() {
	w.mu.Lock()
	if w.started || w.state == StateStopped {
		w.mu.Unlock()
		return
	}
	w.started = true
	w.mu.Unlock()
	go w.pollLoop()
}

// applyWindowsTick evaluates a single polling tick while holding w.mu.
// Caller must check w.state != StateStopped before calling.
func (w *Watchdog) applyWindowsTick(now time.Time, onBattery bool, batteryPct uint8, userIdle time.Duration, userActive bool, sustainedIdleDuration time.Duration) (invokePause bool, pauseReason string, invokeResume bool, onPauseFn func(string), onResumeFn func()) {
	if userActive {
		w.lastActive = now
	}
	w.status.InputTelemetryAvailable = true
	w.status.OnBattery = onBattery
	w.status.BatteryPercent = batteryPct
	w.status.UserActive = userActive
	w.status.UserIdleDuration = userIdle
	w.status.SustainedIdlePeriod = sustainedIdleDuration

	shouldPause := false
	targetState := StateRunning

	if onBattery && !w.cfg.IgnoreBattery {
		shouldPause = true
		targetState = StatePausedBattery
		pauseReason = "Laptop switched to battery power"
	} else if userActive && !w.cfg.IgnoreUserActivity {
		shouldPause = true
		targetState = StatePausedUserActive
		pauseReason = "Student input detected (keyboard/mouse/gaming)"
	}

	if shouldPause {
		if w.status.State != targetState {
			prevWasRunning := w.status.State == StateRunning
			w.state = targetState
			w.status.State = targetState
			w.status.LastPauseReason = pauseReason
			w.status.LastPauseTime = now
			if prevWasRunning && w.onPause != nil {
				return true, pauseReason, false, w.onPause, nil
			}
		}
		return false, "", false, nil, nil
	}

	canResume := (!onBattery || w.cfg.IgnoreBattery) &&
		(!userActive || w.cfg.IgnoreUserActivity) &&
		(w.cfg.IgnoreUserActivity || sustainedIdleDuration >= w.cfg.ResumeGracePeriod)

	if w.status.State != StateRunning && canResume {
		w.state = StateRunning
		w.status.State = StateRunning
		if w.onResume != nil {
			return false, "", true, nil, w.onResume
		}
		return false, "", false, nil, nil
	}

	w.status.State = w.state
	return false, "", false, nil, nil
}

func (w *Watchdog) pollLoop() {
	defer close(w.doneChan)
	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()

	var sustainedIdleStart time.Time

	for {
		select {
		case <-w.stopChan:
			return
		case <-ticker.C:
			onBattery, batteryPct := w.queryPowerStatus()
			userIdle := w.queryUserIdle()
			userActive := userIdle < w.cfg.UserActiveThreshold

			now := time.Now()
			if userActive {
				sustainedIdleStart = time.Time{}
			} else if sustainedIdleStart.IsZero() {
				sustainedIdleStart = now
			}

			sustainedIdleDuration := time.Duration(0)
			if !sustainedIdleStart.IsZero() {
				sustainedIdleDuration = now.Sub(sustainedIdleStart)
			}

			w.mu.Lock()
			if w.state == StateStopped {
				w.mu.Unlock()
				return
			}
			invokePause, pauseReason, invokeResume, pauseFn, resumeFn := w.applyWindowsTick(
				now, onBattery, batteryPct, userIdle, userActive, sustainedIdleDuration,
			)
			w.mu.Unlock()

			if invokePause {
				pauseFn(pauseReason)
			} else if invokeResume {
				resumeFn()
			}
		}
	}
}

func (w *Watchdog) queryPowerStatus() (onBattery bool, batteryPct uint8) {
	var sps systemPowerStatus
	ret, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&sps)))
	if ret == 0 {
		return false, 100 // Fallback assuming AC power if query fails
	}
	// ACLineStatus == 0 indicates battery power
	return sps.ACLineStatus == 0, sps.BatteryLifePercent
}

func computeTickElapsed(currentTick, lastInputTick uint32) time.Duration {
	elapsed := currentTick - lastInputTick
	return time.Duration(elapsed) * time.Millisecond
}

func (w *Watchdog) queryUserIdle() time.Duration {
	var lii lastInputInfo
	lii.cbSize = uint32(unsafe.Sizeof(lii))

	ret, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii)))
	if ret == 0 {
		return 60 * time.Second // Fallback assuming idle if query fails
	}

	tickRet, _, _ := procGetTickCount64.Call()
	currentTick := uint32(tickRet)

	return computeTickElapsed(currentTick, lii.dwTime)
}
