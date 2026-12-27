//go:build !windows

package watchdog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIsLinuxOnBattery_ScansMainsSupplies(t *testing.T) {
	base := t.TempDir()

	// 1. Battery-only entry (no Mains) -> false
	batDir := filepath.Join(base, "BAT0")
	if err := os.MkdirAll(batDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(batDir, "type"), []byte("Battery\n"), 0644)
	if isLinuxOnBattery(base) {
		t.Fatalf("expected false when no Mains power supply exists")
	}

	// 2. Mains supply ADP1 offline (0) -> on battery (true)
	adpDir := filepath.Join(base, "ADP1")
	if err := os.MkdirAll(adpDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(adpDir, "type"), []byte("Mains\n"), 0644)
	_ = os.WriteFile(filepath.Join(adpDir, "online"), []byte("0\n"), 0644)
	if !isLinuxOnBattery(base) {
		t.Fatalf("expected true when Mains supply ADP1 is offline (0)")
	}

	// 3. Second Mains supply ACAD online (1) -> on AC power (false)
	acadDir := filepath.Join(base, "ACAD")
	if err := os.MkdirAll(acadDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(acadDir, "type"), []byte("Mains\n"), 0644)
	_ = os.WriteFile(filepath.Join(acadDir, "online"), []byte("1\n"), 0644)
	if isLinuxOnBattery(base) {
		t.Fatalf("expected false when at least one Mains supply is online (1)")
	}
}

func TestLinuxBatteryPercent(t *testing.T) {
	base := t.TempDir()
	if got := linuxBatteryPercent(base); got != 100 {
		t.Fatalf("expected default 100 with no battery, got %d", got)
	}

	batDir := filepath.Join(base, "BAT0")
	if err := os.MkdirAll(batDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batDir, "capacity"), []byte("67\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := linuxBatteryPercent(base); got != 67 {
		t.Fatalf("expected 67, got %d", got)
	}

	// Clamp values above 100
	if err := os.WriteFile(filepath.Join(batDir, "capacity"), []byte("120\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := linuxBatteryPercent(base); got != 100 {
		t.Fatalf("expected clamped 100, got %d", got)
	}
}

func TestApplyLinuxTick_ResumeGracePeriod(t *testing.T) {
	pauses := 0
	resumes := 0
	w := NewWatchdog(Config{
		ResumeGracePeriod: 10 * time.Second,
	}, func(string) { pauses++ }, func() { resumes++ })

	var acRestoredAt time.Time
	t0 := time.Now()

	// Switch to battery -> pause immediately
	invokePause, _, invokeResume, _, _ := w.applyLinuxTick(t0, true, 50, false, 0, &acRestoredAt)
	if !invokePause || invokeResume || w.state != StatePausedBattery {
		t.Fatalf("expected pause on battery, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.state)
	}
	if w.status.BatteryPercent != 50 {
		t.Fatalf("expected BatteryPercent=50, got %d", w.status.BatteryPercent)
	}

	// AC restored at t0+1s -> start grace period, do not resume yet
	invokePause, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(1*time.Second), false, 51, false, 0, &acRestoredAt)
	if invokePause || invokeResume || w.state != StatePausedBattery {
		t.Fatalf("expected to stay paused during grace period, got state=%q", w.state)
	}

	// At t0+9s (8s elapsed < 10s grace) -> still paused
	_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(9*time.Second), false, 52, false, 0, &acRestoredAt)
	if invokeResume || w.state != StatePausedBattery {
		t.Fatalf("expected to stay paused at 8s elapsed, got state=%q", w.state)
	}

	// Brief battery blip resets acRestoredAt
	_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(10*time.Second), true, 52, false, 0, &acRestoredAt)
	if invokeResume || !acRestoredAt.IsZero() {
		t.Fatalf("expected battery blip to reset acRestoredAt")
	}

	// AC restored again at t0+12s; resume only at t0+22s
	_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(12*time.Second), false, 53, false, 0, &acRestoredAt)
	if invokeResume || w.state != StatePausedBattery {
		t.Fatalf("expected grace period restart at t0+12s")
	}
	_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(21*time.Second), false, 54, false, 0, &acRestoredAt)
	if invokeResume || w.state != StatePausedBattery {
		t.Fatalf("expected to stay paused at 9s elapsed after blip")
	}
	_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(22*time.Second), false, 55, false, 0, &acRestoredAt)
	if !invokeResume || w.state != StateRunning {
		t.Fatalf("expected resume after grace period, got resume=%v state=%q", invokeResume, w.state)
	}
	_ = pauses
	_ = resumes
}

func TestApplyLinuxTick_X11ActivityPauseResumeAndIgnore(t *testing.T) {
	t.Run("pause on X11 activity hold grace and resume after sustained idle", func(t *testing.T) {
		pauses := 0
		resumes := 0
		w := NewWatchdog(Config{
			UserActiveThreshold: 1 * time.Second,
			ResumeGracePeriod:   10 * time.Second,
		}, func(string) { pauses++ }, func() { resumes++ })

		var acRestoredAt time.Time
		t0 := time.Now()

		// Running on AC, X11 reports user active (200ms idle < 1s threshold)
		invokePause, reason, invokeResume, _, _ := w.applyLinuxTick(t0, false, 100, true, 200*time.Millisecond, &acRestoredAt)
		if !invokePause || invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected StatePausedUserActive pause, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.state)
		}
		if reason != "User input detected (X11 activity)" {
			t.Fatalf("unexpected pause reason: %q", reason)
		}

		// User becomes idle at t0+1s -> start sustained idle grace timer, remain paused
		invokePause, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(1*time.Second), false, 100, true, 2*time.Second, &acRestoredAt)
		if invokePause || invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected to remain paused at start of idle grace, got state=%q", w.state)
		}

		// At t0+9s (8s idle < 10s grace) -> still paused
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(9*time.Second), false, 100, true, 10*time.Second, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected to remain paused during idle grace period, got state=%q", w.state)
		}

		// Transition to battery while already paused updates LastPauseReason without double-firing onPause
		invokePause, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(10*time.Second), true, 80, true, 11*time.Second, &acRestoredAt)
		if invokePause || invokeResume || w.state != StatePausedBattery {
			t.Fatalf("expected silent transition to StatePausedBattery, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.state)
		}
		if w.status.LastPauseReason != "Host switched to battery power" {
			t.Fatalf("expected LastPauseReason updated to battery reason, got %q", w.status.LastPauseReason)
		}

		// AC restored at t0+12s; must wait ResumeGracePeriod (10s) after AC restore too
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(12*time.Second), false, 81, true, 13*time.Second, &acRestoredAt)
		if invokeResume || w.state != StatePausedBattery {
			t.Fatalf("expected to wait for AC grace period after restore, got state=%q", w.state)
		}
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(22*time.Second), false, 82, true, 23*time.Second, &acRestoredAt)
		if !invokeResume || w.state != StateRunning {
			t.Fatalf("expected resume once both AC and idle grace periods elapsed, got resume=%v state=%q", invokeResume, w.state)
		}
	})

	t.Run("IgnoreUserActivity prevents X11 pause", func(t *testing.T) {
		w := NewWatchdog(Config{
			UserActiveThreshold: 1 * time.Second,
			ResumeGracePeriod:   10 * time.Second,
			IgnoreUserActivity:  true,
		}, func(string) {}, func() {})

		var acRestoredAt time.Time
		invokePause, _, invokeResume, _, _ := w.applyLinuxTick(time.Now(), false, 100, true, 50*time.Millisecond, &acRestoredAt)
		if invokePause || invokeResume || w.state != StateRunning {
			t.Fatalf("expected IgnoreUserActivity=true to stay running, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.state)
		}
		if !w.status.UserActive {
			t.Fatal("expected status.UserActive to still report telemetry accurately")
		}
	})

	t.Run("transient telemetry loss during StatePausedUserActive waits grace period", func(t *testing.T) {
		pauses := 0
		resumes := 0
		w := NewWatchdog(Config{
			UserActiveThreshold: 1 * time.Second,
			ResumeGracePeriod:   10 * time.Second,
		}, func(string) { pauses++ }, func() { resumes++ })

		var acRestoredAt time.Time
		t0 := time.Now()

		// Pause on active user input
		invokePause, _, invokeResume, _, _ := w.applyLinuxTick(t0, false, 100, true, 100*time.Millisecond, &acRestoredAt)
		if !invokePause || invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected pause on active user, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.state)
		}

		// Transient xprintidle failure (hasInputTelemetry=false) must NOT immediately unpause
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(200*time.Millisecond), false, 100, false, 0, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected transient telemetry loss not to immediately resume, got resume=%v state=%q", invokeResume, w.state)
		}

		// Still within grace period -> remains paused
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(9*time.Second), false, 100, false, 0, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected to remain paused during grace period on telemetry loss, got state=%q", w.state)
		}

		// Recovery showing user still active resets the sustained idle timer
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(9500*time.Millisecond), false, 100, true, 100*time.Millisecond, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive || !w.platform.sustainedIdleStart.IsZero() {
			t.Fatalf("expected recovered active telemetry to reset sustainedIdleStart and stay paused")
		}

		// Permanently broken telemetry starts a fresh grace window at t0+10s and resumes at t0+20s (no deadlock)
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(10*time.Second), false, 100, false, 0, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected fresh grace period at t0+10s, got state=%q", w.state)
		}
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(19900*time.Millisecond), false, 100, false, 0, &acRestoredAt)
		if invokeResume || w.state != StatePausedUserActive {
			t.Fatalf("expected to remain paused at 9.9s elapsed, got state=%q", w.state)
		}
		_, _, invokeResume, _, _ = w.applyLinuxTick(t0.Add(20*time.Second), false, 100, false, 0, &acRestoredAt)
		if !invokeResume || w.state != StateRunning {
			t.Fatalf("expected resume after grace period even if telemetry stays unavailable, got resume=%v state=%q", invokeResume, w.state)
		}
	})
}
