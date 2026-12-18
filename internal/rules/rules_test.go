package rules

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func config(t *testing.T, doc string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// what compose prints for a stack that follows every rule, and for one that
// follows none.
const (
	good = `{"name":"good","services":{"app":{"image":"x","user":"1000:1000","cap_drop":["ALL"],
		"networks":{"lab":{"ipv4_address":"10.0.0.5"}},"volumes":[{"type":"bind","source":"/a","target":"/b"}]}},
		"networks":{"lab":{}}}`
	bad = `{"name":"bad","services":{"app":{"image":"x","ports":[{"target":80,"published":"80"}],
		"networks":{"default":null},"volumes":[{"type":"volume","source":"data","target":"/d"}]},
		"host":{"image":"x","network_mode":"host","user":"root","cap_drop":["NET_RAW"]}}}`
)

func findings(res Result) []string {
	var out []string
	for _, f := range res.Findings {
		out = append(out, f.Rule+":"+f.Subject)
	}
	slices.Sort(out)
	return out
}

func TestTheStarterRulesAcceptAStackThatFollowsThem(t *testing.T) {
	res := Evaluate(Defaults(), Input{
		Config: config(t, good), Files: []string{"compose.yaml"},
		Containers: []Container{{Name: "good-app-1", Service: "app", LogDriver: "json-file", LogOptions: map[string]string{"max-size": "10m"}}},
	})
	if len(res.Findings) != 0 || len(res.Errors) != 0 {
		t.Errorf("findings %v, errors %v", findings(res), res.Errors)
	}
}

func TestTheStarterRulesFindWhatBreaksThem(t *testing.T) {
	res := Evaluate(Defaults(), Input{
		Config: config(t, bad), Files: []string{"compose.yaml", "extra.yml"},
		Containers: []Container{
			{Name: "bad-app-1", Service: "app", LogDriver: "json-file"},
			{Name: "bad-app-2", Service: "app", LogDriver: "json-file"},
			{Name: "bad-host-1", Service: "host", LogDriver: "local"},
		},
	})
	want := []string{
		"cap-drop:app", "cap-drop:host", "log-rotation:app", "no-named-volumes:app", "no-ports:app",
		"static-ip:app", "user-1000:app", "user-1000:host", "yaml-only:",
	}
	if got := findings(res); !slices.Equal(got, want) || len(res.Errors) != 0 {
		t.Errorf("findings\n got %v\nwant %v\nerrors %v", got, want, res.Errors)
	}
}

func TestADisabledRuleIsNotChecked(t *testing.T) {
	rs := Defaults()
	for i := range rs {
		rs[i].Enabled = rs[i].ID == "no-ports"
	}
	res := Evaluate(rs, Input{Config: config(t, bad)})
	if got := findings(res); !slices.Equal(got, []string{"no-ports:app"}) {
		t.Errorf("findings = %v", got)
	}
}

func TestARuleThatCannotBeUsedIsRefusedOnSave(t *testing.T) {
	ok := Rule{ID: "r1", Title: "t", Scope: ScopeService, Check: `has(service.user)`, Message: "m", Enabled: true}
	if err := Validate(ok); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Rule){
		"a bad id":             func(r *Rule) { r.ID = "Bad ID" },
		"no title":             func(r *Rule) { r.Title = "" },
		"no message":           func(r *Rule) { r.Message = "" },
		"an unknown scope":     func(r *Rule) { r.Scope = "host" },
		"no check":             func(r *Rule) { r.Check = "" },
		"a syntax error":       func(r *Rule) { r.Check = `has(service.user` },
		"an unknown variable":  func(r *Rule) { r.Check = `container.name == "x"` },
		"not a boolean":        func(r *Rule) { r.Check = `service.user` },
		"a number":             func(r *Rule) { r.Check = `1 + 2` },
		"a check that is long": func(r *Rule) { r.Check = strings.Repeat("true && ", 400) + "true" },
	} {
		r := ok
		mutate(&r)
		if err := Validate(r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
		}
	}
}

func TestABrokenRuleIsReportedAndNeverPasses(t *testing.T) {
	// It compiles, and fails when it runs: `service.user` is not a number.
	r := Rule{ID: "runtime", Title: "t", Scope: ScopeService, Check: `service.user > 5`, Message: "m", Enabled: true}
	res := Evaluate([]Rule{r}, Input{Config: config(t, bad)})
	if len(res.Findings) != 0 || len(res.Errors) != 1 || res.Errors[0].Rule != "runtime" {
		t.Errorf("result = %+v", res)
	}
	stale := Rule{ID: "late", Title: "t", Scope: "gone", Check: `true`, Message: "m", Enabled: true}
	if res := Evaluate([]Rule{stale}, Input{}); len(res.Errors) != 1 {
		t.Errorf("a rule with a scope that is gone = %+v", res)
	}
}

func TestACheckThatDoesTooMuchWorkIsStopped(t *testing.T) {
	r := Rule{
		ID: "slow", Title: "t", Scope: ScopeStack, Message: "m", Enabled: true,
		Check: `config.services.all(a, config.services.all(b, config.services.all(c, config.services.all(d, config.services.all(e, true)))))`,
	}
	services := map[string]any{}
	for i := range 40 {
		services[strings.Repeat("s", i+1)] = map[string]any{}
	}
	res := Evaluate([]Rule{r}, Input{Config: map[string]any{"services": services}})
	if len(res.Errors) != 1 {
		t.Errorf("result = %+v", res)
	}
}

func TestACustomRuleSeesWhatItsScopeGives(t *testing.T) {
	rs := []Rule{
		{ID: "image-pinned", Title: "t", Scope: ScopeService, Check: `service.image.contains(":") && name != ""`, Message: "unpinned", Enabled: true},
		{ID: "has-name", Title: "t", Scope: ScopeStack, Check: `config.name == "bad"`, Message: "wrong name", Enabled: true},
	}
	res := Evaluate(rs, Input{Config: config(t, bad)})
	if got := findings(res); !slices.Equal(got, []string{"image-pinned:app", "image-pinned:host"}) {
		t.Errorf("findings = %v, errors %v", got, res.Errors)
	}
}
