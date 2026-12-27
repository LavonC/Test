//go:build !windows

package watchdog

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const idleQueryMinInterval = 500 * time.Millisecond

type platformState struct {
	xprintidlePath     string
	lastIdleQuery      time.Time
	lastIdleDur        time.Duration
	lastIdleOK         bool
	sustainedIdleStart time.Time
}

func isInputTelemetrySupported() bool {
	if os.Getenv("DISPLAY") == "" {
		return false
	}
	_, err := exec.LookPath("xprintidle")
	return err == nil
}

// Start begins the polling loop on Linux/macOS.
func (w *Watchdog) Start() {
	var xprintidlePath string
	if os.Getenv("DISPLAY") != "" {
		if path, err := exec.LookPath("xprintidle"); err == nil {
			xprintidlePath = path
		}
	}

	w.mu.Lock()
	if w.started || w.state == StateStopped {
		w.mu.Unlock()
		return
	}
	w.platform.xprintidlePath = xprintidlePath
	w.started = true
	w.mu.Unlock()
	go w.pollLoop()
}

// applyLinuxTick evaluates a single polling tick while holding w.mu.
// Caller must check w.state != StateStopped before calling.
func (w *Watchdog) applyLinuxTick(now time.Time, onBattery bool, batteryPct uint8, hasInputTelemetry bool, userIdle time.Duration, acRestoredAt *time.Time) (invokePause bool, pauseReason string, invokeResume bool, onPauseFn func(string), onResumeFn func()) {
	w.status.InputTelemetryAvailable = hasInputTelemetry
	w.status.OnBattery = onBattery
	w.status.BatteryPercent = batteryPct

	var userActive bool
	var sustainedIdleDuration time.Duration
	if hasInputTelemetry {
		w.status.UserIdleDuration = userIdle
		userActive = userIdle < w.cfg.UserActiveThreshold
		w.status.UserActive = userActive
		if userActive {
			w.lastActive = now
			w.platform.sustainedIdleStart = time.Time{}
		} else {
			if w.platform.sustainedIdleStart.IsZero() {
				w.platform.sustainedIdleStart = now
			}
			sustainedIdleDuration = now.Sub(w.platform.sustainedIdleStart)
		}
	} else {
		w.status.UserIdleDuration = 0
		w.status.UserActive = false
		if w.state == StatePausedUserActive {
			if w.platform.sustainedIdleStart.IsZero() {
				w.platform.sustainedIdleStart = now
			}
			sustainedIdleDuration = now.Sub(w.platform.sustainedIdleStart)
		} else {
			w.platform.sustainedIdleStart = time.Time{}
		}
	}

	if onBattery {
		*acRestoredAt = time.Time{}
	} else if acRestoredAt.IsZero() {
		*acRestoredAt = now
	}

	shouldPause := false
	targetState := StateRunning
	if onBattery && !w.cfg.IgnoreBattery {
		shouldPause = true
		targetState = StatePausedBattery
		pauseReason = "Host switched to battery power"
	} else if hasInputTelemetry && userActive && !w.cfg.IgnoreUserActivity {
		shouldPause = true
		targetState = StatePausedUserActive
		pauseReason = "User input detected (X11 activity)"
	}

	if shouldPause {
		w.status.SustainedIdlePeriod = 0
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

	if w.state == StateRunning {
		w.status.State = StateRunning
		w.status.SustainedIdlePeriod = sustainedIdleDuration
		return false, "", false, nil, nil
	}

	acGraceElapsed := time.Duration(0)
	if !onBattery && !acRestoredAt.IsZero() {
		acGraceElapsed = now.Sub(*acRestoredAt)
	}
	acReady := w.cfg.IgnoreBattery || (!onBattery && acGraceElapsed >= w.cfg.ResumeGracePeriod)
	idleReady := true
	if hasInputTelemetry && !w.cfg.IgnoreUserActivity {
		idleReady = !userActive && sustainedIdleDuration >= w.cfg.ResumeGracePeriod
	} else if !hasInputTelemetry && w.state == StatePausedUserActive && !w.cfg.IgnoreUserActivity {
		idleReady = sustainedIdleDuration >= w.cfg.ResumeGracePeriod
	}

	if (hasInputTelemetry || w.state == StatePausedUserActive) && !w.cfg.IgnoreUserActivity {
		if !w.cfg.IgnoreBattery && !onBattery && acGraceElapsed < sustainedIdleDuration {
			w.status.SustainedIdlePeriod = acGraceElapsed
		} else {
			w.status.SustainedIdlePeriod = sustainedIdleDuration
		}
	} else if !onBattery {
		w.status.SustainedIdlePeriod = acGraceElapsed
	} else {
		w.status.SustainedIdlePeriod = 0
	}

	if acReady && idleReady {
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

	var acRestoredAt time.Time

	for {
		select {
		case <-w.stopChan:
			return
		case <-ticker.C:
			onBattery := w.queryLinuxBattery()
			batteryPct := linuxBatteryPercent("/sys/class/power_supply")
			now := time.Now()
			userIdle, hasInput := w.queryXPrintIdle(now)

			w.mu.Lock()
			if w.state == StateStopped {
				w.mu.Unlock()
				return
			}
			invokePause, pauseReason, invokeResume, pauseFn, resumeFn := w.applyLinuxTick(
				now, onBattery, batteryPct, hasInput, userIdle, &acRestoredAt,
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

func (w *Watchdog) queryLinuxBattery() bool {
	return isLinuxOnBattery("/sys/class/power_supply")
}

func (w *Watchdog) queryXPrintIdle(now time.Time) (time.Duration, bool) {
	w.mu.RLock()
	path := w.platform.xprintidlePath
	lastQuery := w.platform.lastIdleQuery
	lastDur := w.platform.lastIdleDur
	lastOK := w.platform.lastIdleOK
	w.mu.RUnlock()

	if path == "" || os.Getenv("DISPLAY") == "" {
		return 0, false
	}
	if !lastQuery.IsZero() && now.Sub(lastQuery) < idleQueryMinInterval {
		return lastDur, lastOK
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, path).Output()

	var dur time.Duration
	var ok bool
	if err == nil {
		ms, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if parseErr == nil && ms >= 0 {
			dur = time.Duration(ms) * time.Millisecond
			ok = true
		}
	}

	w.mu.Lock()
	w.platform.lastIdleQuery = now
	w.platform.lastIdleDur = dur
	w.platform.lastIdleOK = ok
	w.mu.Unlock()
	return dur, ok
}

func linuxBatteryPercent(baseDir string) uint8 {
	matches, err := filepath.Glob(filepath.Join(baseDir, "BAT*", "capacity"))
	if err != nil || len(matches) == 0 {
		return 100
	}
	sort.Strings(matches)
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		v, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			continue
		}
		if v < 0 {
			return 0
		}
		if v > 100 {
			return 100
		}
		return uint8(v)
	}
	return 100
}

func isLinuxOnBattery(baseDir string) bool {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return false
	}
	foundMains := false
	anyOnline := false
	for _, entry := range entries {
		supplyDir := filepath.Join(baseDir, entry.Name())
		typeData, err := os.ReadFile(filepath.Join(supplyDir, "type"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(typeData)) != "Mains" {
			continue
		}
		foundMains = true
		onlineData, err := os.ReadFile(filepath.Join(supplyDir, "online"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(onlineData)) == "1" {
			anyOnline = true
			break
		}
	}
	if !foundMains {
		return false
	}
	return !anyOnline
}
