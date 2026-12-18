// Package rules checks a stack against the user's standards. A rule is data: an
// expression in CEL, the Common Expression Language, that is true when the
// stack complies. Evaluating rules is a pure function of the rules and the
// documents given to it, so it runs anywhere and is tested without Docker.
package rules

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"sync"

	"cel.dev/cel-go/cel"
)

// Scope says what a rule is checked against, and so how often.
type Scope string

// The scopes. A rule's expression sees different variables in each.
const (
	// ScopeService is checked once for each service of the stack, with `name`,
	// `service` (its resolved configuration) and `config` (the whole stack's).
	ScopeService Scope = "service"
	// ScopeStack is checked once, with `config`, the resolved configuration.
	ScopeStack Scope = "stack"
	// ScopeFiles is checked once, with `files`, the names of the compose files,
	// and `config`.
	ScopeFiles Scope = "files"
	// ScopeContainer is checked once for each container, with `container`:
	// its `name`, `service`, `log_driver` and `log_options`.
	ScopeContainer Scope = "container"
)

// Scopes lists them all.
var Scopes = []Scope{ScopeService, ScopeStack, ScopeFiles, ScopeContainer}

// Limits on what a rule may be.
const (
	MaxCheck   = 2000
	MaxTitle   = 120
	MaxMessage = 300
	// costLimit bounds the work one evaluation of an expression may do.
	costLimit = 100000
)

// Rule is a check. Check is true when what it looks at complies.
type Rule struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Scope   Scope  `json:"scope"`
	Check   string `json:"check"`
	Message string `json:"message" doc:"what a finding says"`
	Enabled bool   `json:"enabled"`
	// Builtin is set for the rules that come with the program, which can be
	// edited all the same and put back.
	Builtin bool `json:"builtin,omitempty"`
}

// ErrInvalid is a rule that cannot be used.
var ErrInvalid = errors.New("invalid rule")

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// vars are the variables each scope's expressions can use.
var vars = map[Scope][]string{
	ScopeService:   {"name", "service", "config"},
	ScopeStack:     {"config"},
	ScopeFiles:     {"files", "config"},
	ScopeContainer: {"container"},
}

func newEnv(scope Scope) (*cel.Env, error) {
	var opts []cel.EnvOption
	for _, v := range vars[scope] {
		t := cel.DynType
		switch v {
		case "name":
			t = cel.StringType
		case "files":
			t = cel.ListType(cel.StringType)
		}
		opts = append(opts, cel.Variable(v, t))
	}
	return cel.NewEnv(opts...)
}

// Validate says whether the rule can be saved: well formed, and its
// expression compiles and gives true or false.
func Validate(r Rule) error {
	_, err := compile(r)
	return err
}

func compile(r Rule) (cel.Program, error) {
	switch {
	case !idPattern.MatchString(r.ID):
		return nil, fmt.Errorf("%w: the id is lowercase letters, digits and dashes, up to 64", ErrInvalid)
	case r.Title == "" || len([]rune(r.Title)) > MaxTitle:
		return nil, fmt.Errorf("%w: the title is 1 to %d characters", ErrInvalid, MaxTitle)
	case r.Message == "" || len([]rune(r.Message)) > MaxMessage:
		return nil, fmt.Errorf("%w: the message is 1 to %d characters", ErrInvalid, MaxMessage)
	case !slices.Contains(Scopes, r.Scope):
		return nil, fmt.Errorf("%w: the scope is one of %v", ErrInvalid, Scopes)
	case r.Check == "" || len(r.Check) > MaxCheck:
		return nil, fmt.Errorf("%w: the check is 1 to %d characters", ErrInvalid, MaxCheck)
	}
	key := string(r.Scope) + "\x00" + r.Check
	programs.mu.Lock()
	defer programs.mu.Unlock()
	if p, ok := programs.byCheck[key]; ok {
		return p, nil
	}
	env, err := newEnv(r.Scope)
	if err != nil {
		return nil, err
	}
	ast, issues := env.Compile(r.Check)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("%w: the check does not compile: %v", ErrInvalid, issues.Err())
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("%w: the check must give true or false, not %s", ErrInvalid, ast.OutputType())
	}
	p, err := env.Program(ast, cel.CostLimit(costLimit))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if len(programs.byCheck) > 500 {
		clear(programs.byCheck)
	}
	programs.byCheck[key] = p
	return p, nil
}

// programs caches what compiling made, by scope and expression.
var programs = struct {
	mu      sync.Mutex
	byCheck map[string]cel.Program
}{byCheck: map[string]cel.Program{}}

// Container is what a rule can see of one container.
type Container struct {
	Name       string
	Service    string
	LogDriver  string
	LogOptions map[string]string
}

// Input is what the rules are checked against. Config is the stack as compose
// resolved it, which holds values that must not leave the host.
type Input struct {
	Config     map[string]any
	Files      []string
	Containers []Container
}

// Finding is a place a rule is not met.
type Finding struct {
	Rule string `json:"rule"`
	// Subject is the service the finding is about, empty for the stack.
	Subject string `json:"subject,omitempty"`
	Message string `json:"message"`
}

// RuleError is a rule that could not be evaluated: it is broken, and says
// nothing of the stack.
type RuleError struct {
	Rule  string `json:"rule"`
	Error string `json:"error"`
}

// Result is what evaluating the rules found.
type Result struct {
	Findings []Finding
	Errors   []RuleError
}

// Evaluate checks the input against every rule that is enabled. A rule that is
// broken is reported once, in Errors, and never passes in silence.
func Evaluate(rs []Rule, in Input) Result {
	var res Result
	for _, r := range rs {
		if !r.Enabled {
			continue
		}
		prog, err := compile(r)
		if err != nil {
			res.Errors = append(res.Errors, RuleError{Rule: r.ID, Error: err.Error()})
			continue
		}
		found, err := run(prog, r, in)
		if err != nil {
			res.Errors = append(res.Errors, RuleError{Rule: r.ID, Error: err.Error()})
			continue
		}
		res.Findings = append(res.Findings, found...)
	}
	return res
}

// check evaluates one expression on one set of variables.
func check(prog cel.Program, vars map[string]any) (bool, error) {
	out, _, err := prog.Eval(vars)
	if err != nil {
		return false, err
	}
	ok, isBool := out.Value().(bool)
	if !isBool {
		return false, fmt.Errorf("the check gave %v, not true or false", out.Type())
	}
	return ok, nil
}

func run(prog cel.Program, r Rule, in Input) ([]Finding, error) {
	config := in.Config
	if config == nil {
		config = map[string]any{}
	}
	var out []Finding
	add := func(subject string) { out = append(out, Finding{Rule: r.ID, Subject: subject, Message: r.Message}) }
	switch r.Scope {
	case ScopeService:
		services, _ := config["services"].(map[string]any)
		names := make([]string, 0, len(services))
		for n := range services {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			ok, err := check(prog, map[string]any{"name": n, "service": services[n], "config": config})
			if err != nil {
				return nil, fmt.Errorf("on service %s: %w", n, err)
			}
			if !ok {
				add(n)
			}
		}
	case ScopeStack:
		ok, err := check(prog, map[string]any{"config": config})
		if err != nil {
			return nil, err
		}
		if !ok {
			add("")
		}
	case ScopeFiles:
		files := in.Files
		if files == nil {
			files = []string{}
		}
		ok, err := check(prog, map[string]any{"files": files, "config": config})
		if err != nil {
			return nil, err
		}
		if !ok {
			add("")
		}
	case ScopeContainer:
		seen := map[string]bool{}
		for _, c := range in.Containers {
			opts := map[string]any{}
			for k, v := range c.LogOptions {
				opts[k] = v
			}
			ok, err := check(prog, map[string]any{"container": map[string]any{
				"name": c.Name, "service": c.Service, "log_driver": c.LogDriver, "log_options": opts,
			}})
			if err != nil {
				return nil, fmt.Errorf("on container %s: %w", c.Name, err)
			}
			if !ok && !seen[c.Service] {
				seen[c.Service] = true // one finding for a service, however many containers
				add(c.Service)
			}
		}
	}
	return out, nil
}
