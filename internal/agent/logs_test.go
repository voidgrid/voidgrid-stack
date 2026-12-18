package agent

import (
	"errors"
	"strings"
	"testing"
)

func TestLineWriterKeepsWholeLinesThatMatch(t *testing.T) {
	var sent []string
	w := &lineWriter{filter: "err", send: func(b []byte) error { sent = append(sent, string(b)); return nil }}
	for _, chunk := range []string{"ok one\nERR", "OR two\nerr", " three", "\nfine\nERR last"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sent, ""); got != "ERROR two\nerr three\nERR last\n" {
		t.Errorf("sent %q", got)
	}
}

func TestLineWriterSendsEachWriteAndCutsALongLine(t *testing.T) {
	var sent []string
	w := &lineWriter{send: func(b []byte) error { sent = append(sent, string(b)); return nil }}
	if _, err := w.Write([]byte("a\nb\n")); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0] != "a\nb\n" {
		t.Errorf("sent %q", sent)
	}
	if _, err := w.Write([]byte(strings.Repeat("x", maxLine+10))); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sent[1:], ""); got != strings.Repeat("x", maxLine)+"\n"+strings.Repeat("x", 10)+"\n" {
		t.Errorf("a long line came as %d bytes", len(got))
	}
}

func TestLineWriterStopsAfterASendFails(t *testing.T) {
	boom := errors.New("gone")
	calls := 0
	w := &lineWriter{send: func([]byte) error { calls++; return boom }}
	for range 3 {
		if _, err := w.Write([]byte("line\n")); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 || !errors.Is(w.close(), boom) {
		t.Errorf("calls = %d", calls)
	}
}
