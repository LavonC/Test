package capbuf

import (
	"sync"
	"testing"
)

func TestBuffer_BoundsAndTruncation(t *testing.T) {
	b := New(5)
	if n, err := b.Write([]byte("abc")); err != nil || n != 3 {
		t.Fatalf("Write(abc) = %d, %v; want 3, nil", n, err)
	}
	if b.Truncated() || b.Len() != 3 || b.String() != "abc" {
		t.Fatalf("unexpected state after first write: len=%d trunc=%v str=%q", b.Len(), b.Truncated(), b.String())
	}
	if got := b.StringWithNotice("[trunc]"); got != "abc" {
		t.Fatalf("StringWithNotice should not append when not truncated, got %q", got)
	}

	if n, err := b.Write([]byte("defgh")); err != nil || n != 5 {
		t.Fatalf("Write(defgh) = %d, %v; want 5, nil", n, err)
	}
	if !b.Truncated() || b.Len() != 5 || b.String() != "abcde" {
		t.Fatalf("unexpected state after truncating write: len=%d trunc=%v str=%q", b.Len(), b.Truncated(), b.String())
	}
	if got := b.StringWithNotice("\n[trunc]"); got != "abcde\n[trunc]" {
		t.Fatalf("StringWithNotice mismatch: got %q", got)
	}
}

func TestBuffer_ZeroAndNegativeLimit(t *testing.T) {
	for _, limit := range []int{0, -10} {
		b := New(limit)
		if n, err := b.Write(nil); err != nil || n != 0 || b.Truncated() {
			t.Fatalf("empty write limit=%d: n=%d err=%v trunc=%v", limit, n, err, b.Truncated())
		}
		if n, err := b.Write([]byte("x")); err != nil || n != 1 || !b.Truncated() || b.Len() != 0 {
			t.Fatalf("non-empty write limit=%d: n=%d err=%v trunc=%v len=%d", limit, n, err, b.Truncated(), b.Len())
		}
	}
}

func TestBuffer_ConcurrentWrites(t *testing.T) {
	b := New(64)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = b.Write([]byte("0123456789"))
				_ = b.Len()
				_ = b.Truncated()
				_ = b.String()
			}
		}()
	}
	wg.Wait()
	if b.Len() != 64 || !b.Truncated() {
		t.Fatalf("expected len=64 truncated=true, got len=%d truncated=%v", b.Len(), b.Truncated())
	}
}
