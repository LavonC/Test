//go:build windows

package watchdog

import (
	"testing"
	"time"
)

func TestComputeTickElapsed_Wraparound(t *testing.T) {
	// Simulate 49.7-day uint32 GetTickCount wraparound:
	// lastInputTick = 0xFFFFFF00 (256 ms before wrap), currentTick = 0x00000100 (256 ms after wrap)
	elapsed := computeTickElapsed(0x00000100, 0xFFFFFF00)
	want := 512 * time.Millisecond
	if elapsed != want {
		t.Fatalf("expected %v across uint32 wraparound, got %v", want, elapsed)
	}
}

func TestApplyWindowsTick_IgnoreBatteryResumeAndPauseReasonRefresh(t *testing.T) {
	now := time.Now()

	// 1. IgnoreBattery: true must allow resuming while still on battery once idle >= ResumeGracePeriod
	w := NewWatchdog(Config{
		IgnoreBattery:       true,
		IgnoreUserActivity:  false,
		UserActiveThreshold: 1 * time.Second,
		ResumeGracePeriod:   30 * time.Second,
	}, func(string) {}, func() {})

	// User active while on battery -> pauses for user activity (not battery)
	invokePause, reason, invokeResume, _, _ := w.applyWindowsTick(now, true, 65, 100*time.Millisecond, true, 0)
	if !invokePause || invokeResume || w.status.State != StatePausedUserActive {
		t.Fatalf("expected pause for user active, got pause=%v resume=%v state=%q", invokePause, invokeResume, w.status.State)
	}
	if reason != "Student input detected (keyboard/mouse/gaming)" {
		t.Fatalf("unexpected pause reason: %q", reason)
	}

	// Idle below grace period -> stays paused
	_, _, invokeResume, _, _ = w.applyWindowsTick(now.Add(10*time.Second), true, 64, 10*time.Second, false, 10*time.Second)
	if invokeResume || w.status.State != StatePausedUserActive {
		t.Fatalf("expected to remain paused before grace period, got state=%q", w.status.State)
	}

	// Idle >= grace period while still on battery -> MUST resume because IgnoreBattery is true
	_, _, invokeResume, _, _ = w.applyWindowsTick(now.Add(31*time.Second), true, 63, 31*time.Second, false, 31*time.Second)
	if !invokeResume || w.status.State != StateRunning {
		t.Fatalf("expected resume with IgnoreBattery=true on battery after grace period, got resume=%v state=%q", invokeResume, w.status.State)
	}

	// 2. Switching between paused states must update LastPauseReason without re-invoking onPause
	w2 := NewWatchdog(Config{
		IgnoreBattery:       false,
		IgnoreUserActivity:  false,
		UserActiveThreshold: 1 * time.Second,
		ResumeGracePeriod:   30 * time.Second,
	}, func(string) {}, func() {})

	// Pause due to user activity first
	invokePause, reason, _, _, _ = w2.applyWindowsTick(now, false, 90, 100*time.Millisecond, true, 0)
	if !invokePause || w2.status.State != StatePausedUserActive {
		t.Fatalf("expected initial pause for user active, got state=%q", w2.status.State)
	}
	if w2.status.LastPauseReason != reason {
		t.Fatalf("expected LastPauseReason=%q, got %q", reason, w2.status.LastPauseReason)
	}

	// Now also unplug battery -> state and LastPauseReason must update to battery, onPause NOT re-fired
	invokePause, _, _, _, _ = w2.applyWindowsTick(now.Add(1*time.Second), true, 89, 100*time.Millisecond, true, 0)
	if invokePause {
		t.Fatalf("did not expect onPause to fire again when transitioning between paused states")
	}
	if w2.status.State != StatePausedBattery {
		t.Fatalf("expected transition to StatePausedBattery, got %q", w2.status.State)
	}
	if w2.status.LastPauseReason != "Laptop switched to battery power" {
		t.Fatalf("expected battery pause reason, got %q", w2.status.LastPauseReason)
	}
}
