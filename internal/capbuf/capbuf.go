// Package capbuf provides a thread-safe bounded buffer implementing io.Writer.
package capbuf

import (
	"bytes"
	"io"
	"sync"
)

// Buffer retains only the first limit bytes written to it while reporting the
// full input length as consumed so noisy producers cannot exhaust memory.
type Buffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

var _ io.Writer = (*Buffer)(nil)

// New creates a Buffer that retains at most limit bytes.
// Negative limits are treated as 0.
func New(limit int) *Buffer {
	if limit < 0 {
		limit = 0
	}
	return &Buffer{limit: limit}
}

// Write appends up to the remaining capacity from p and marks the buffer
// truncated if any bytes from p are discarded. It always returns len(p), nil.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if remaining > len(p) {
			remaining = len(p)
		}
		_, _ = b.buf.Write(p[:remaining])
	}
	if len(p) > remaining {
		b.truncated = true
	}
	return len(p), nil
}

// String returns the retained bytes as a string.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// StringWithNotice returns the retained bytes as a string, appending notice
// if any written bytes were discarded.
func (b *Buffer) StringWithNotice(notice string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.truncated {
		return s + notice
	}
	return s
}

// Truncated reports whether any written bytes were discarded.
func (b *Buffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// Len returns the number of retained bytes currently stored in the buffer.
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}
