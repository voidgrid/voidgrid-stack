package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/rules"
)

func TestTheStarterRulesAreSeededOnceAndStayEdited(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	defaults := rules.Defaults()
	if err := s.SeedRules(ctx, defaults); err != nil {
		t.Fatal(err)
	}
	got, err := s.Rules(ctx)
	if err != nil || len(got) != len(defaults) || got[0].ID != defaults[0].ID || !got[0].Builtin {
		t.Fatalf("rules = %+v, %v", got, err)
	}

	edited := got[1]
	edited.Enabled, edited.Message = false, "my words"
	if err := s.PutRule(ctx, edited); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRule(ctx, got[2].ID); err != nil {
		t.Fatal(err)
	}
	custom := rules.Rule{ID: "mine", Title: "t", Scope: rules.ScopeStack, Check: "true", Message: "m", Enabled: true}
	if err := s.PutRule(ctx, custom); err != nil {
		t.Fatal(err)
	}

	// Seeding again, as at every start, changes none of that.
	if err := s.SeedRules(ctx, defaults); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Rules(ctx)
	if len(after) != len(defaults) || after[1].Enabled || after[1].Message != "my words" || after[len(after)-1].ID != "mine" {
		t.Errorf("after seeding again: %+v", after)
	}
	for _, r := range after {
		if r.ID == got[2].ID {
			t.Errorf("a deleted rule came back: %s", r.ID)
		}
	}

	// Restoring puts the starter rules back, and leaves the user's own.
	if err := s.RestoreRules(ctx, defaults); err != nil {
		t.Fatal(err)
	}
	restored, _ := s.Rules(ctx)
	if len(restored) != len(defaults)+1 || !restored[1].Enabled || restored[1].Message == "my words" {
		t.Errorf("restored: %+v", restored)
	}
	if err := s.DeleteRule(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting a rule that is not there = %v", err)
	}
}

func TestWaiversAreReplacedExpireAndGoWithTheirRuleOrHost(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SeedRules(ctx, rules.Defaults()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	w := Waiver{ID: "w1", HostID: "h1", Dir: "/d", Project: "p", Rule: "no-ports", Service: "web", Reason: "needs 80", Actor: "me", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := s.AddWaiver(ctx, w); err != nil {
		t.Fatal(err)
	}
	got, err := s.Waivers(ctx, "h1")
	if err != nil || len(got) != 1 || got[0].Reason != "needs 80" || !got[0].ExpiresAt.Equal(w.ExpiresAt) || got[0].Expired(now) || !got[0].Expired(now.Add(time.Hour)) {
		t.Fatalf("waivers = %+v, %v", got, err)
	}

	// The same rule, stack and service again changes it.
	again := w
	again.ID, again.Reason, again.ExpiresAt = "w2", "still needs 80", time.Time{}
	if err := s.AddWaiver(ctx, again); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Waivers(ctx, "h1"); len(got) != 1 || got[0].Reason != "still needs 80" || !got[0].ExpiresAt.IsZero() || got[0].Expired(now.Add(1000*time.Hour)) {
		t.Errorf("after waiving again: %+v", got)
	}

	other := w
	other.ID, other.Service = "w3", ""
	if err := s.AddWaiver(ctx, other); err != nil {
		t.Fatal(err)
	}
	unknown := w
	unknown.ID, unknown.Rule = "w4", "no-such-rule"
	if err := s.AddWaiver(ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("a waiver for a rule that is not there = %v", err)
	}
	if got, _ = s.Waivers(ctx, "h1"); len(got) != 2 {
		t.Fatalf("waivers = %+v", got)
	}
	if err := s.DeleteWaiver(ctx, got[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteWaiver(ctx, got[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting twice = %v", err)
	}
	if err := s.DeleteRule(ctx, "no-ports"); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Waivers(ctx, "h1"); len(got) != 0 {
		t.Errorf("a waiver outlived its rule: %+v", got)
	}
}
