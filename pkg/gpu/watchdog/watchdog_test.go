package watchdog

import (
	"testing"
	"time"
)

func TestWatchdog_StopWithoutStartDoesNotDeadlock(t *testing.T) {
	w := NewWatchdog(Config{
		PollInterval: 20 * time.Millisecond,
	}, nil, nil)

	done := make(chan struct{})
	go func() {
		w.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("Watchdog.Stop() deadlocked when called without Start()")
	}

	if st := w.Status(); st.State != StateStopped {
		t.Fatalf("expected StateStopped after Stop(), got %q", st.State)
	}
}

func TestWatchdog_StopRaceFreedom(t *testing.T) {
	for i := 0; i < 40; i++ {
		w := NewWatchdog(Config{
			PollInterval:       1 * time.Millisecond,
			ResumeGracePeriod:  1 * time.Millisecond,
			IgnoreBattery:      true,
			IgnoreUserActivity: true,
		}, nil, nil)
		w.Start()
		time.Sleep(time.Duration(i%4) * time.Millisecond)
		w.Stop()
		if st := w.Status(); st.State != StateStopped {
			t.Fatalf("iteration %d: expected StateStopped after Stop(), got %q", i, st.State)
		}
		// Calling Stop() repeatedly must remain idempotent and safe.
		w.Stop()
		// Starting after Stop() must be ignored.
		w.Start()
		if st := w.Status(); st.State != StateStopped {
			t.Fatalf("iteration %d: Start() after Stop() mutated state to %q", i, st.State)
		}
	}
}
