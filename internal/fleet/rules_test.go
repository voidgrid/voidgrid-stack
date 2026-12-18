package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// ruleRig is a rig whose host checks the starter rules. Its stack breaks some
// of them, and has an environment value that must never be reported.
func ruleRig(t *testing.T) *rig {
	t.Helper()
	engine := &engineLog{routes: map[string]string{
		"/containers/abc123def4567890/json": `{"Config":{},"HostConfig":{"LogConfig":{"Type":"json-file","Config":{}}}}`,
	}}
	r := newRigWith(t, "/srv/stacks/web", engine, nil, "/srv/stacks")
	r.compose.config = `{"name":"web","services":{"app":{"image":"nginx","user":"1000:1000","cap_drop":["ALL"],
		"ports":[{"target":80}],"environment":{"DB_PASSWORD":"hunter2-secret"},
		"networks":{"lab":{"ipv4_address":"10.0.0.5"}}}}}`
	if err := r.db.SeedRules(context.Background(), rules.Defaults()); err != nil {
		t.Fatal(err)
	}
	r.fleet.ListAll(context.Background())
	return r
}

func (r *rig) webStack(t *testing.T) stacks.Stack {
	t.Helper()
	list, err := r.fleet.Stacks(context.Background())
	if err != nil || len(list) != 1 || len(list[0].Stacks) != 1 {
		t.Fatalf("stacks = %+v, %v", list, err)
	}
	return list[0].Stacks[0]
}

func found(s stacks.Stack) []string {
	var out []string
	for _, f := range s.Findings {
		out = append(out, f.Rule+":"+f.Subject)
	}
	slices.Sort(out)
	return out
}

func TestAHostChecksItsStacksAgainstTheRulesAndReportsOnlyWhatItFinds(t *testing.T) {
	r := ruleRig(t)
	s := r.webStack(t)
	want := []string{"log-rotation:app", "no-ports:app"}
	if got := found(s); !slices.Equal(got, want) {
		t.Fatalf("findings = %v, want %v", got, want)
	}
	if s.Findings[0].Title == "" || s.Findings[0].Message == "" {
		t.Errorf("a finding lacks its title or message: %+v", s.Findings)
	}
	// What the host resolved never reaches the server.
	if all := fmt.Sprintf("%+v", r.webStack(t)); strings.Contains(all, "hunter2-secret") {
		t.Errorf("an environment value reached the server: %s", all)
	}
}

func TestARuleChangedOnTheServerChangesWhatHostsFind(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	all, _ := r.fleet.Rules(ctx)
	for _, rule := range all {
		if rule.ID == "no-ports" {
			rule.Enabled = false
			if err := r.fleet.SaveRule(ctx, rule); err != nil {
				t.Fatal(err)
			}
		}
	}
	custom := rules.Rule{ID: "image-pinned", Title: "Image has a tag", Scope: rules.ScopeService, Check: `service.image.contains(":")`, Message: "has no tag", Enabled: true}
	if err := r.fleet.SaveRule(ctx, custom); err != nil {
		t.Fatal(err)
	}
	r.fleet.Wait()
	r.fleet.ListAll(ctx)
	if got := found(r.webStack(t)); !slices.Equal(got, []string{"image-pinned:app", "log-rotation:app"}) {
		t.Errorf("findings = %v", got)
	}
	if err := r.fleet.SaveRule(ctx, rules.Rule{ID: "bad", Title: "t", Scope: rules.ScopeService, Check: "service.", Message: "m", Enabled: true}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a rule that does not compile = %v", err)
	}
}

func TestABrokenRuleIsReportedByTheHostNotPassedInSilence(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	if err := r.fleet.SaveRule(ctx, rules.Rule{ID: "runtime", Title: "Runtime failure", Scope: rules.ScopeService, Check: `service.user > 5`, Message: "m", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r.fleet.Wait()
	r.fleet.ListAll(ctx)
	list, _ := r.fleet.Stacks(ctx)
	if len(list[0].RuleErrors) != 1 || list[0].RuleErrors[0].Rule != "runtime" || list[0].RuleErrors[0].Title != "Runtime failure" {
		t.Errorf("rule errors = %+v", list[0].RuleErrors)
	}
	if slices.Contains(found(list[0].Stacks[0]), "runtime:app") {
		t.Error("a broken rule produced a finding")
	}
}

func TestAWaiverMovesAFindingAndRemovingItBringsItBack(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	req := WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "no-ports", Service: "app", Reason: "needs 80", Actor: "tester"}
	w, err := r.fleet.Waive(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	s := r.webStack(t)
	if got := found(s); !slices.Equal(got, []string{"log-rotation:app"}) || len(s.Waived) != 1 || s.Waived[0].Reason != "needs 80" || s.Waived[0].Actor != "tester" || s.Waived[0].ExpiresAt != nil {
		t.Fatalf("after waiving: findings %v, waived %+v", got, s.Waived)
	}
	views, _ := r.fleet.WaiversOf(ctx, r.host.ID, "/srv/stacks/web", "web")
	if len(views) != 1 || views[0].Status != WaiverActive || views[0].Title == "" {
		t.Errorf("waivers = %+v", views)
	}

	if _, err := r.fleet.Unwaive(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := found(r.webStack(t)); !slices.Equal(got, []string{"log-rotation:app", "no-ports:app"}) {
		t.Errorf("after removing the waiver: %v", got)
	}
}

func TestAWaiverForTheWholeStackCoversEveryServiceOfARule(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "log-rotation", Reason: "the host rotates", Actor: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := found(r.webStack(t)); !slices.Equal(got, []string{"no-ports:app"}) {
		t.Errorf("findings = %v", got)
	}
	// One for another stack covers nothing here.
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "other", Dir: "/srv/stacks/other", Rule: "no-ports", Reason: "x", Actor: "t"}); !errors.Is(err, ErrNoStack) {
		t.Errorf("a waiver for a stack that is not there = %v", err)
	}
}

func TestAnExpiredWaiverCoversNothingAndIsSaidSo(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	soon := time.Now().Add(1100 * time.Millisecond)
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "no-ports", Service: "app", Reason: "temporary", Expires: soon, Actor: "t"}); err != nil {
		t.Fatal(err)
	}
	if got := found(r.webStack(t)); slices.Contains(got, "no-ports:app") {
		t.Fatalf("a waiver that has not run out does not cover: %v", got)
	}
	time.Sleep(time.Until(soon) + 1100*time.Millisecond) // waivers end on a whole second
	if got := found(r.webStack(t)); !slices.Contains(got, "no-ports:app") {
		t.Errorf("an expired waiver still covers: %v", got)
	}
	if views, _ := r.fleet.WaiversOf(ctx, r.host.ID, "/srv/stacks/web", "web"); len(views) != 1 || views[0].Status != WaiverExpired {
		t.Errorf("waivers = %+v", views)
	}
}

func TestAWaiverThatMatchesNothingIsKeptAndSaidSo(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	// user-1000 passes in this stack: there is nothing to cover.
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "user-1000", Reason: "in case", Actor: "t"}); err != nil {
		t.Fatal(err)
	}
	if views, _ := r.fleet.WaiversOf(ctx, r.host.ID, "/srv/stacks/web", "web"); len(views) != 1 || views[0].Status != WaiverUnmatched {
		t.Errorf("waivers = %+v", views)
	}
}

func TestOnlyAWaiverThatMakesSenseIsAccepted(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	ok := WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "no-ports", Service: "app", Reason: "needs 80", Actor: "t"}
	for name, mutate := range map[string]func(*WaiverRequest){
		"no reason":          func(w *WaiverRequest) { w.Reason = "  " },
		"a long reason":      func(w *WaiverRequest) { w.Reason = strings.Repeat("x", MaxReason+1) },
		"an unknown rule":    func(w *WaiverRequest) { w.Rule = "no-such-rule" },
		"an unknown service": func(w *WaiverRequest) { w.Service = "ghost" },
		"a date in the past": func(w *WaiverRequest) { w.Expires = time.Now().Add(-time.Hour) },
		"a date too far on":  func(w *WaiverRequest) { w.Expires = time.Now().AddDate(10, 0, 0) },
	} {
		w := ok
		mutate(&w)
		if _, err := r.fleet.Waive(ctx, w); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
		}
	}
	bad := ok
	bad.HostID = "nope"
	if _, err := r.fleet.Waive(ctx, bad); !errors.Is(err, ErrNoHost) {
		t.Errorf("an unknown host = %v", err)
	}
}

func TestFindingsAreKeptWhenTheHostGoesAway(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	if err := r.db.EditHost(ctx, r.host.ID, "alpha", "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	r.fleet.ListAll(ctx)
	list, _ := r.fleet.Stacks(ctx)
	if list[0].Error == "" || !slices.Equal(found(list[0].Stacks[0]), []string{"log-rotation:app", "no-ports:app"}) || list[0].AsOf.IsZero() {
		t.Errorf("after losing the host: %+v", list[0])
	}
	// A waiver still works with no host to ask.
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "no-ports", Reason: "needs 80", Actor: "t"}); err != nil {
		t.Fatal(err)
	}
	list, _ = r.fleet.Stacks(ctx)
	if !slices.Equal(found(list[0].Stacks[0]), []string{"log-rotation:app"}) {
		t.Errorf("with the host away: %v", found(list[0].Stacks[0]))
	}
}

func TestDeletingARuleRemovesItsWaivers(t *testing.T) {
	r := ruleRig(t)
	ctx := context.Background()
	if _, err := r.fleet.Waive(ctx, WaiverRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Rule: "no-ports", Reason: "x", Actor: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := r.fleet.RemoveRule(ctx, "no-ports"); err != nil {
		t.Fatal(err)
	}
	if views, _ := r.fleet.WaiversOf(ctx, r.host.ID, "/srv/stacks/web", "web"); len(views) != 0 {
		t.Errorf("waivers = %+v", views)
	}
	if err := r.fleet.RestoreRules(ctx); err != nil {
		t.Fatal(err)
	}
	all, _ := r.fleet.Rules(ctx)
	if !slices.ContainsFunc(all, func(x rules.Rule) bool { return x.ID == "no-ports" }) {
		t.Error("restore did not bring the rule back")
	}
}
