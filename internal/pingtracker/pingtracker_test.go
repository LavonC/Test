package pingtracker

import (
	"strings"
	"testing"
	"time"
)

func TestTracker_NewPingAndCompletePong(t *testing.T) {
	tr := New()
	now := time.Now()
	tr.nowFn = func() time.Time { return now }

	pingID, err := tr.NewPing("peer-a")
	if err != nil {
		t.Fatalf("NewPing failed: %v", err)
	}
	if len(pingID) != 32 {
		t.Fatalf("expected 32-char hex ping ID (16 random bytes), got %d (%q)", len(pingID), pingID)
	}

	// Wrong peer cannot spoof pong
	if _, ok := tr.CompletePong("peer-evil", pingID); ok {
		t.Fatalf("expected spoofed pong from wrong peer to be rejected")
	}

	now = now.Add(42 * time.Millisecond)
	rtt, ok := tr.CompletePong("peer-a", pingID)
	if !ok {
		t.Fatalf("expected valid pong to succeed")
	}
	if rtt != 42*time.Millisecond {
		t.Fatalf("expected RTT 42ms, got %v", rtt)
	}

	// Replay must fail
	if _, ok := tr.CompletePong("peer-a", pingID); ok {
		t.Fatalf("expected replayed pong to be rejected")
	}
}

func TestTracker_CancelAndExpiry(t *testing.T) {
	tr := New()
	now := time.Now()
	tr.nowFn = func() time.Time { return now }

	cancelledID, err := tr.NewPing("peer-a")
	if err != nil {
		t.Fatalf("NewPing failed: %v", err)
	}
	tr.CancelPing(cancelledID)
	if _, ok := tr.CompletePong("peer-a", cancelledID); ok {
		t.Fatalf("expected cancelled ping to fail")
	}

	expiredID, err := tr.NewPing("peer-a")
	if err != nil {
		t.Fatalf("NewPing failed: %v", err)
	}
	now = now.Add(PendingTTL + time.Second)
	if _, ok := tr.CompletePong("peer-a", expiredID); ok {
		t.Fatalf("expected expired ping to fail")
	}
	tr.mu.Lock()
	_, stillPresent := tr.pendingPings[expiredID]
	tr.mu.Unlock()
	if stillPresent {
		t.Fatalf("expected expired pending ping entry to be evicted")
	}
}

func TestTracker_AllowIncomingPing_BoundsAndRateLimit(t *testing.T) {
	tr := New()
	now := time.Now()

	if tr.AllowIncomingPing("peer-a", "", now) {
		t.Fatalf("expected empty ping payload to be rejected")
	}
	if tr.AllowIncomingPing("peer-a", strings.Repeat("a", MaxPayloadBytes+1), now) {
		t.Fatalf("expected oversized ping payload to be rejected")
	}
	if !tr.AllowIncomingPing("peer-a", "ok-1", now) {
		t.Fatalf("expected first ping to be allowed")
	}
	if !tr.AllowIncomingPing("peer-a", "ok-2", now.Add(100*time.Millisecond)) {
		t.Fatalf("expected second ping within window to be allowed")
	}
	if tr.AllowIncomingPing("peer-a", "ok-3", now.Add(200*time.Millisecond)) {
		t.Fatalf("expected third ping within 1s window to be rate-limited")
	}
	// Separate peer has its own bucket
	if !tr.AllowIncomingPing("peer-b", "ok-1", now.Add(200*time.Millisecond)) {
		t.Fatalf("expected separate peer ping to be allowed")
	}
	// After 1s window resets
	if !tr.AllowIncomingPing("peer-a", "ok-4", now.Add(time.Second)) {
		t.Fatalf("expected ping after 1s window reset to be allowed")
	}
}
