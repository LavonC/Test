// Package pingtracker tracks outstanding peer-to-peer ping probes with rate limiting and spoof resistance.
package pingtracker

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

const (
	// MaxPayloadBytes is the maximum permitted length of an incoming ping or pong identifier.
	MaxPayloadBytes = 64
	// MaxPingsPerSec is the per-peer incoming ping rate limit.
	MaxPingsPerSec = 2
	// PendingTTL is how long an outstanding ping remains valid before expiring.
	PendingTTL = 60 * time.Second
)

type pendingPing struct {
	peerID string
	sentAt time.Time
}

type peerRate struct {
	windowStart time.Time
	count       int
}

// Tracker manages outstanding outbound pings and incoming ping rate limits across peers.
type Tracker struct {
	mu           sync.Mutex
	pendingPings map[string]pendingPing
	rateByPeer   map[string]peerRate
	nowFn        func() time.Time
}

// New constructs a Tracker using time.Now as its clock.
func New() *Tracker {
	return &Tracker{
		pendingPings: make(map[string]pendingPing),
		rateByPeer:   make(map[string]peerRate),
		nowFn:        time.Now,
	}
}

// NewPing generates a 16-byte random hex ping ID bound to peerID and records its send time.
func (t *Tracker) NewPing(peerID string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	pingID := hex.EncodeToString(raw[:])
	now := t.nowFn()
	t.mu.Lock()
	for id, entry := range t.pendingPings {
		if now.Sub(entry.sentAt) > PendingTTL {
			delete(t.pendingPings, id)
		}
	}
	t.pendingPings[pingID] = pendingPing{peerID: peerID, sentAt: now}
	t.mu.Unlock()
	return pingID, nil
}

// CancelPing removes an outstanding ping entry if sending failed or timed out.
func (t *Tracker) CancelPing(pingID string) {
	t.mu.Lock()
	delete(t.pendingPings, pingID)
	t.mu.Unlock()
}

// AllowIncomingPing validates payload bounds and enforces the per-peer incoming ping rate limit.
func (t *Tracker) AllowIncomingPing(peerID, payload string, now time.Time) bool {
	if len(payload) == 0 || len(payload) > MaxPayloadBytes {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.rateByPeer) > 256 {
		for k, v := range t.rateByPeer {
			if now.Sub(v.windowStart) >= 5*time.Second {
				delete(t.rateByPeer, k)
			}
		}
	}
	st := t.rateByPeer[peerID]
	if st.windowStart.IsZero() || now.Sub(st.windowStart) >= time.Second {
		t.rateByPeer[peerID] = peerRate{windowStart: now, count: 1}
		return true
	}
	if st.count >= MaxPingsPerSec {
		return false
	}
	st.count++
	t.rateByPeer[peerID] = st
	return true
}

// CompletePong verifies that pingID matches an outstanding ping sent to peerID and returns its measured RTT.
func (t *Tracker) CompletePong(peerID, pingID string) (time.Duration, bool) {
	if len(pingID) == 0 || len(pingID) > MaxPayloadBytes {
		return 0, false
	}
	t.mu.Lock()
	entry, ok := t.pendingPings[pingID]
	if !ok || entry.peerID != peerID {
		t.mu.Unlock()
		return 0, false
	}
	delete(t.pendingPings, pingID)
	t.mu.Unlock()
	rtt := t.nowFn().Sub(entry.sentAt)
	if rtt < 0 || rtt > PendingTTL {
		return 0, false
	}
	return rtt, true
}
