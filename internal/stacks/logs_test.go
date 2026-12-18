package stacks

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLogArgs(t *testing.T) {
	st := Stack{Service: []Service{{Name: "app"}, {Name: "old", Orphan: true}}}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))
	for _, c := range []struct {
		opts    LogOptions
		service string
		want    string
	}{
		{LogOptions{}, "", "logs --no-color --timestamps"},
		{LogOptions{Tail: 20, Follow: true}, "app", "logs --no-color --timestamps --follow --tail 20 app"},
		{LogOptions{Since: at, Until: at.Add(time.Hour)}, "old", "logs --no-color --timestamps --since 2026-12-01T09:00:00Z --until 2026-12-01T10:00:00Z old"},
	} {
		args, err := LogArgs(c.opts, c.service, st)
		if got := strings.Join(args, " "); err != nil || got != c.want {
			t.Errorf("%+v %q = %q, %v", c.opts, c.service, got, err)
		}
	}
	for name, c := range map[string]struct {
		opts    LogOptions
		service string
	}{
		"unknown service":    {LogOptions{}, "nope"},
		"a flag":             {LogOptions{}, "--all"},
		"negative tail":      {LogOptions{Tail: -1}, ""},
		"huge tail":          {LogOptions{Tail: MaxTail + 1}, ""},
		"until before since": {LogOptions{Since: at, Until: at.Add(-time.Hour)}, ""},
	} {
		if _, err := LogArgs(c.opts, c.service, st); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
		}
	}
}
