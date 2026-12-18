package outbuf

import (
	"strings"
	"testing"
	"time"
)

func TestReadByPosition(t *testing.T) {
	b := New(10)
	if _, _, wait := b.Read(0, 5); wait == nil {
		t.Fatal("an empty buffer gives nothing to wait on")
	}
	if _, err := b.Write([]byte("hello world")); err != nil {
		t.Fatal(err)
	}
	data, next, _ := b.Read(6, 100)
	if string(data) != "world" || next != 11 {
		t.Errorf("Read(6) = %q, %d", data, next)
	}
	data, next, _ = b.Read(0, 4)
	if string(data) != "hell" || next != 4 {
		t.Errorf("Read(0, 4) = %q, %d", data, next)
	}
}

func TestOldOutputIsDroppedButPositionsHold(t *testing.T) {
	b := New(10)
	for range 5 {
		if _, err := b.Write([]byte(strings.Repeat("x", 10))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Write([]byte("END")); err != nil {
		t.Fatal(err)
	}
	if b.End() != 53 {
		t.Errorf("End = %d, want 53", b.End())
	}
	data, next, _ := b.Read(0, 1000)
	if next != 53 || !strings.HasSuffix(string(data), "xxxEND") || len(data) > 20 {
		t.Errorf("after dropping: %d bytes, next %d", len(data), next)
	}
	if got := string(b.Tail(6)); got != "xxxEND" {
		t.Errorf("Tail = %q", got)
	}
}

func TestReadersAreWoken(t *testing.T) {
	b := New(10)
	_, _, wait := b.Read(0, 1)
	go func() {
		time.Sleep(10 * time.Millisecond)
		if _, err := b.Write([]byte("x")); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-wait:
	case <-time.After(5 * time.Second):
		t.Fatal("not woken by a write")
	}
}
