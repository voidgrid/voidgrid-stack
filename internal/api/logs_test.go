package api

import (
	"errors"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
)

func TestParseWhen(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"":                     {},
		"15m":                  now.Add(-15 * time.Minute),
		"2h":                   now.Add(-2 * time.Hour),
		"1d":                   now.AddDate(0, 0, -1),
		"2026-12-01T10:00:00Z": time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	} {
		if got, err := ParseWhen(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"yesterday", "-5m", "1x", "99999d", "--since"} {
		if _, err := ParseWhen(in, now); !errors.Is(err, fleet.ErrInvalid) {
			t.Errorf("%q = %v", in, err)
		}
	}
}

func TestLogNameHasNothingTheShellOrHeaderCouldUse(t *testing.T) {
	if got := logName("my stack\"\r\n", "a/b"); got != "my_stack___-a_b.log" {
		t.Errorf("name = %q", got)
	}
}
