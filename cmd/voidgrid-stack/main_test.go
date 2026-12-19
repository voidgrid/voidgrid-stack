package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/version"
)

func TestRunRejectsBadArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"server", "extra"}} {
		if err := run(context.Background(), args, &bytes.Buffer{}); !errors.Is(err, errUsage) {
			t.Errorf("run(%q) = %v, want the usage error", args, err)
		}
	}
}

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"version"}, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), version.Version+"\n"; got != want {
		t.Errorf("version printed %q, want %q", got, want)
	}
}

func TestAgentNeedsAServerAndToken(t *testing.T) {
	t.Setenv("VGSTACK_SERVER", "")
	t.Setenv("VGSTACK_TOKEN", "")
	t.Setenv("VGSTACK_DATA", t.TempDir())
	t.Setenv("VGSTACK_AGENT_LISTEN", "127.0.0.1:0")
	if err := run(context.Background(), []string{"agent"}, &bytes.Buffer{}); err == nil {
		t.Fatal("want an error")
	}
}

func TestAgentStopsWithContext(t *testing.T) {
	t.Setenv("VGSTACK_SERVER", "127.0.0.1:1")
	t.Setenv("VGSTACK_TOKEN", "vgst1-"+strings.Repeat("a", 32)+"-"+strings.Repeat("0", 32))
	t.Setenv("VGSTACK_DATA", t.TempDir())
	t.Setenv("VGSTACK_AGENT_LISTEN", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx, []string{"agent"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}
