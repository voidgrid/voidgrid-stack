package snapshots

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func at(n int) time.Time { return time.Date(2026, 12, 18, 10, 0, n, 0, time.UTC) }

func TestSaveListAndReadKeepsWhatWasSaved(t *testing.T) {
	s := Store{Root: t.TempDir()}
	for i, c := range []string{"web-app-1", "web-db-1"} {
		svc := strings.Split(c, "-")[1]
		if err := s.Save("web-1a2b", Snapshot{Service: svc, Container: c, Reason: ReasonDown, At: at(i)}, []byte("line "+c+"\n")); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List("web-1a2b")
	if err != nil || len(got) != 2 || got[0].Container != "web-db-1" || got[1].Service != "app" || got[0].Reason != "down" || !got[0].At.Equal(at(1)) || got[0].Size != 14 {
		t.Fatalf("list = %+v, %v", got, err)
	}
	b, err := s.Read("web-1a2b", got[1].ID)
	if err != nil || string(b) != "line web-app-1\n" {
		t.Errorf("read = %q, %v", b, err)
	}
	info, _ := os.Stat(filepath.Join(s.Root, "web-1a2b", got[1].ID))
	dir, _ := os.Stat(filepath.Join(s.Root, "web-1a2b"))
	if info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Errorf("modes: file %v, dir %v", info.Mode().Perm(), dir.Mode().Perm())
	}
	if none, err := s.List("other-0000"); err != nil || len(none) != 0 {
		t.Errorf("a stack with none = %v, %v", none, err)
	}
}

func TestOnlyANameFromAListIsRead(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if err := os.WriteFile(filepath.Join(s.Root, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../secret", "../../etc/passwd", "secret", "a~b~c~d.log", "", "20261218T100000.000000000Z~a~b~c/../../x.log"} {
		if _, err := s.Read("web-1a2b", name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Read(%q) = %v", name, err)
		}
	}
	for _, stack := range []string{"../x", "", "a/b", ".."} {
		if _, err := s.Read(stack, "20261218T100000.000000000Z~a~b~down.log"); !errors.Is(err, ErrInvalid) {
			t.Errorf("stack %q = %v", stack, err)
		}
	}
	if err := s.Save("web-1a2b", Snapshot{Service: "a~b", Container: "c", Reason: "down", At: at(0)}, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("a name with the separator = %v", err)
	}
}

func TestOnlyTheNewestFivePerContainerAreKept(t *testing.T) {
	s := Store{Root: t.TempDir()}
	for i := range 8 {
		if err := s.Save("web-1a2b", Snapshot{Service: "app", Container: "web-app-1", Reason: ReasonRedeploy, At: at(i)}, []byte("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save("web-1a2b", Snapshot{Service: "db", Container: "web-db-1", Reason: ReasonRedeploy, At: at(0)}, []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := s.List("web-1a2b")
	if len(got) != 6 {
		t.Fatalf("kept %d: %+v", len(got), got)
	}
	var oldest time.Time
	for _, sn := range got {
		if sn.Service == "app" && (oldest.IsZero() || sn.At.Before(oldest)) {
			oldest = sn.At
		}
	}
	if !oldest.Equal(at(3)) {
		t.Errorf("the oldest kept is %v, want the fourth", oldest)
	}
}

func TestTheOldestGoWhenTheStackIsOverItsSize(t *testing.T) {
	s := Store{Root: t.TempDir()}
	chunk := make([]byte, 20<<20)
	for i := range 4 {
		sn := Snapshot{Service: fmt.Sprintf("s%d", i), Container: fmt.Sprintf("c%d", i), Reason: ReasonDown, At: at(i)}
		if err := s.Save("web-1a2b", sn, chunk); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.List("web-1a2b")
	if len(got) != 2 || got[0].Service != "s3" || got[1].Service != "s2" {
		t.Errorf("kept %+v, want the newest two (40 MiB of 50)", got)
	}
}

func TestTailKeepsWholeLinesWithinTheLimits(t *testing.T) {
	text := []byte("one\ntwo\nthree\nfour\n")
	for _, c := range []struct {
		lines, bytes int
		want         string
	}{
		{2, 100, "three\nfour\n"},
		{0, 100, "one\ntwo\nthree\nfour\n"},
		{10, 100, "one\ntwo\nthree\nfour\n"},
		{10, 12, "three\nfour\n"}, // cut mid "two": that line goes whole
		{1, 100, "four\n"},
	} {
		if got := string(Tail(text, c.lines, c.bytes)); got != c.want {
			t.Errorf("Tail(%d lines, %d bytes) = %q, want %q", c.lines, c.bytes, got, c.want)
		}
	}
	if got := string(Tail([]byte("a\nb"), 1, 100)); got != "b" {
		t.Errorf("no final newline: %q", got)
	}
}

func TestSelectFiltersIgnoringCaseThenTails(t *testing.T) {
	text := []byte("a Error 1\nb ok\nc ERROR 2\nd error 3\n")
	if got := string(Select(text, "error", 0)); got != "a Error 1\nc ERROR 2\nd error 3\n" {
		t.Errorf("filter = %q", got)
	}
	if got := string(Select(text, "error", 2)); got != "c ERROR 2\nd error 3\n" {
		t.Errorf("filter and tail = %q", got)
	}
	if got := string(Select(text, "", 1)); got != "d error 3\n" {
		t.Errorf("tail = %q", got)
	}
	if got := string(Select(text, "nothing", 0)); got != "" {
		t.Errorf("no match = %q", got)
	}
}
