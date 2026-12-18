package fleet

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

func (r *rig) logRequest(service string, o stacks.LogOptions, filter string) LogRequest {
	return LogRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Service: service, LogOptions: o, Filter: filter}
}

// readAll reads a stream to its end.
func readAll(t *testing.T, s *LogStream) (string, error) {
	t.Helper()
	var sb strings.Builder
	for {
		data, err := s.Next()
		sb.Write(data)
		if errors.Is(err, io.EOF) {
			return sb.String(), nil
		}
		if err != nil {
			return sb.String(), err
		}
	}
}

func TestLogsComeFromTheAgentForTheStacksOwnFiles(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	if err := r.db.SetStackProfiles(ctx, r.host.ID, "/srv/stacks/web", "web", []string{"debug"}); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s, err := r.fleet.OpenLogs(ctx, r.logRequest("app", stacks.LogOptions{Tail: 50, Since: since}, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := readAll(t, s)
	want := "running logs --no-color --timestamps --tail 50 --since 2026-12-01T10:00:00Z app\n"
	if err != nil || got != want {
		t.Errorf("logs = %q, %v", got, err)
	}
	if _, profiles := r.compose.last(); strings.Join(profiles, ",") != "debug" {
		t.Errorf("profiles = %v", profiles)
	}
}

func TestLogsCanBeFiltered(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	for filter, want := range map[string]bool{"TIMESTAMPS": true, "nothing like this": false} {
		s, err := r.fleet.OpenLogs(ctx, r.logRequest("", stacks.LogOptions{}, filter))
		if err != nil {
			t.Fatal(err)
		}
		got, err := readAll(t, s)
		s.Close()
		if err != nil || (got != "") != want {
			t.Errorf("filter %q = %q, %v", filter, got, err)
		}
	}
}

func TestOnlyWhatTheStackHasCanBeReadFromItsLogs(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	for name, req := range map[string]LogRequest{
		"a service that is not there": r.logRequest("nope", stacks.LogOptions{}, ""),
		"a flag for a service":        r.logRequest("--all", stacks.LogOptions{}, ""),
		"too many lines":              r.logRequest("", stacks.LogOptions{Tail: stacks.MaxTail + 1}, ""),
		"a filter that is too long":   r.logRequest("", stacks.LogOptions{}, strings.Repeat("x", 300)),
	} {
		if s, err := r.fleet.OpenLogs(ctx, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
			if s != nil {
				s.Close()
			}
		}
	}
	other := r.logRequest("", stacks.LogOptions{}, "")
	other.Dir = "/etc"
	if _, err := r.fleet.OpenLogs(ctx, other); !errors.Is(err, ErrNoStack) {
		t.Errorf("a directory outside the stacks = %v", err)
	}
	other = r.logRequest("", stacks.LogOptions{}, "")
	other.HostID = "nope"
	if _, err := r.fleet.OpenLogs(ctx, other); !errors.Is(err, ErrNoHost) {
		t.Errorf("an unknown host = %v", err)
	}
	if len(r.compose.runs) != 0 {
		t.Errorf("compose ran: %v", r.compose.runs)
	}
}

func TestAFollowEndsWhenTheCallerLeaves(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	r.compose.gate = make(chan struct{}) // compose keeps running until its context ends
	s, err := r.fleet.OpenLogs(ctx, r.logRequest("", stacks.LogOptions{Follow: true}, ""))
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.Next()
	if err != nil || !strings.Contains(string(data), "--follow") {
		t.Fatalf("first lines = %q, %v", data, err)
	}
	s.Close()
	if _, err := s.Next(); err == nil {
		t.Error("a closed stream went on")
	}
}

func TestALogsFailureIsReported(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	r.compose.exit = 1
	s, err := r.fleet.OpenLogs(ctx, r.logRequest("", stacks.LogOptions{}, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := readAll(t, s); err == nil || !strings.Contains(err.Error(), "status 1") {
		t.Errorf("a failing compose = %v", err)
	}
}
