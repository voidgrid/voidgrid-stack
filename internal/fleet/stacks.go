package fleet

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// listTimeout is longer than a ping's: a first listing parses every file.
const listTimeout = time.Minute

type listed struct {
	stacks     []stacks.Stack
	ruleErrors []RuleError
	at         time.Time // of the last successful listing
	err        string    // of the last attempt
}

// RuleError is a rule the host could not evaluate.
type RuleError struct {
	Rule  string `json:"rule"`
	Title string `json:"title,omitempty"`
	Error string `json:"error"`
}

// HostStacks is what one host was last known to run.
type HostStacks struct {
	Host   store.Host
	Online bool
	Stacks []stacks.Stack
	AsOf   time.Time // zero if never listed since the server started
	Error  string
	// RuleErrors are rules that were broken when the host last checked.
	RuleErrors []RuleError
}

// Stacks returns every host with its stacks, by host name.
func (f *Fleet) Stacks(ctx context.Context) ([]HostStacks, error) {
	hosts, err := f.db.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	ruleSet, err := f.db.Rules(ctx)
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	for _, r := range ruleSet {
		titles[r.ID] = r.Title
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HostStacks, 0, len(hosts))
	for _, h := range hosts {
		profiles, err := f.db.StackProfiles(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		ingress, err := f.db.StackIngress(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		waivers, err := f.db.Waivers(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		l := f.listed[h.ID]
		list := make([]stacks.Stack, len(l.stacks))
		for i, s := range l.stacks {
			s.Profiles = profiles[[2]string{s.Dir, s.Project}] // s is a copy
			s.Findings, s.Waived = applyWaivers(s, titles, waivers, time.Now())
			s.UpdatesAvailable = availableFor(f.avail, h, s, time.Now())
			s.Ingress = ingress[[2]string{s.Dir, s.Project}]
			list[i] = s
		}
		var broken []RuleError
		for _, e := range l.ruleErrors {
			e.Title = titles[e.Rule]
			broken = append(broken, e)
		}
		out = append(out, HostStacks{Host: h, Online: Online(h), Stacks: list, AsOf: l.at, Error: l.err, RuleErrors: broken})
	}
	return out, nil
}

// ListAll asks every host for its stacks.
func (f *Fleet) ListAll(ctx context.Context) {
	hosts, err := f.db.Hosts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("list hosts", "err", err)
		}
		return
	}
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Go(func() { f.list(ctx, h) })
	}
	wg.Wait()
}

// list keeps the previous stacks when a host cannot be asked.
func (f *Fleet) list(ctx context.Context, h store.Host) {
	found, broken, err := f.askStacks(ctx, h)
	if ctx.Err() != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.listed[h.ID]
	switch {
	case status.Code(err) == codes.Unimplemented:
		l.err = "this agent is too old to list stacks: update it"
	case err != nil:
		l.err = err.Error()
		if s, ok := status.FromError(err); ok {
			l.err = s.Message()
		}
	default:
		l = listed{stacks: found, ruleErrors: broken, at: time.Now()}
	}
	f.listed[h.ID] = l
}

func (f *Fleet) askStacks(ctx context.Context, h store.Host) ([]stacks.Stack, []RuleError, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	ruleSet, err := f.db.Rules(ctx)
	if err != nil {
		return nil, nil, err
	}
	req := &agentpb.ListStacksRequest{}
	for _, r := range ruleSet {
		if r.Enabled {
			req.Rules = append(req.Rules, &agentpb.Rule{Id: r.ID, Scope: string(r.Scope), Check: r.Check, Message: r.Message})
		}
	}
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Debug("close the connection to a host", "err", err)
		}
	}()
	res, err := agentpb.NewAgentClient(conn).ListStacks(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	out := []stacks.Stack{}
	for _, p := range res.GetStacks() {
		s := stacks.Stack{Project: p.GetProject(), Dir: p.GetDir(), Files: p.GetFiles(), Error: p.GetError(), Service: []stacks.Service{}}
		for _, ps := range p.GetServices() {
			svc := stacks.Service{Name: ps.GetName(), Image: ps.GetImage(), Profiles: ps.GetProfiles(), Orphan: ps.GetOrphan(), Containers: []stacks.Container{}}
			for _, c := range ps.GetContainers() {
				svc.Containers = append(svc.Containers, stacks.Container{
					Name: c.GetName(), Image: c.GetImage(), State: c.GetState(), Health: c.GetHealth(),
					ExitCode: int(c.GetExitCode()), Status: c.GetStatus(), Idle: c.GetIdle(),
				})
			}
			s.Service = append(s.Service, svc)
		}
		for _, f := range p.GetFindings() {
			s.Findings = append(s.Findings, stacks.Finding{Rule: f.GetRule(), Subject: f.GetSubject(), Message: f.GetMessage()})
		}
		out = append(out, s)
	}
	var broken []RuleError
	for _, e := range res.GetRuleErrors() {
		broken = append(broken, RuleError{Rule: e.GetRule(), Error: e.GetError()})
	}
	return out, broken, nil
}
