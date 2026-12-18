// Package outbuf holds the output of a job: the last part of it, addressed by
// the position of each byte from the start, so a reader can ask for "what comes
// after byte N" however much has been dropped.
package outbuf

import "sync"

// Buffer keeps at least the last limit bytes written, and up to twice that.
type Buffer struct {
	mu      sync.Mutex
	base    int64 // position of data[0]
	data    []byte
	limit   int
	changed chan struct{}
}

// New returns a Buffer that keeps at least the last limit bytes.
func New(limit int) *Buffer { return &Buffer{limit: limit, changed: make(chan struct{})} }

// Write appends p and wakes the readers waiting for more.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > 2*b.limit {
		drop := len(b.data) - b.limit
		b.data = append([]byte(nil), b.data[drop:]...)
		b.base += int64(drop)
	}
	b.wakeLocked()
	return len(p), nil
}

// Notify wakes the readers without adding anything, for when the writer is done.
func (b *Buffer) Notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wakeLocked()
}

func (b *Buffer) wakeLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// Read returns up to limit bytes from position from, or from the first byte still
// held if that is later. With nothing to return, wait is closed on the next
// write or Notify.
func (b *Buffer) Read(from int64, limit int) (data []byte, next int64, wait <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	from = max(from, b.base)
	end := b.base + int64(len(b.data))
	if from >= end {
		return nil, from, b.changed
	}
	n := min(int64(limit), end-from)
	start := from - b.base
	return append([]byte(nil), b.data[start:start+n]...), from + n, nil
}

// End is the position after the last byte written.
func (b *Buffer) End() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + int64(len(b.data))
}

// Tail returns at most the last n bytes.
func (b *Buffer) Tail(n int) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.data) > n {
		return append([]byte(nil), b.data[len(b.data)-n:]...)
	}
	return append([]byte(nil), b.data...)
}
