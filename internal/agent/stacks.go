package agent

import (
	"context"
	"math"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// newFinder reads compose files with the host's compose.
func newFinder(host Host, compose Compose) *stacks.Finder {
	return stacks.NewFinder(host.StackDirs, compose.Config)
}

// ListStacks implements the Agent service.
func (s *service) ListStacks(ctx context.Context, req *agentpb.ListStacksRequest) (*agentpb.ListStacksResponse, error) {
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &agentpb.ListStacksResponse{}
	rs := protoRules(req.GetRules())
	listed := s.finder.List(ctx, containers)
	var logs map[string]docker.LogConfig
	if slices.ContainsFunc(rs, func(r rules.Rule) bool { return r.Scope == rules.ScopeContainer }) {
		var ids []string
		for _, st := range listed {
			for _, svc := range st.Service {
				for _, c := range svc.Containers {
					ids = append(ids, c.ID)
				}
			}
		}
		logs = s.logCfg.forListing(ctx, docker.New(s.host.DockerSocket), ids)
	}
	broken := map[string]bool{}
	for _, st := range listed {
		p := &agentpb.Stack{Project: st.Project, Dir: st.Dir, Files: st.Files, Error: st.Error}
		for _, svc := range st.Service {
			ps := &agentpb.Service{Name: svc.Name, Image: svc.Image, Profiles: svc.Profiles, Orphan: svc.Orphan}
			for _, c := range svc.Containers {
				ps.Containers = append(ps.Containers, &agentpb.Container{
					Name: c.Name, Image: c.Image, State: c.State, Health: c.Health,
					ExitCode: int32(max(0, min(c.ExitCode, math.MaxInt32))), Status: c.Status, Idle: c.Idle,
				})
			}
			p.Services = append(p.Services, ps)
		}
		res := checkRules(st, rs, logs)
		for _, f := range res.Findings {
			p.Findings = append(p.Findings, &agentpb.Finding{Rule: f.Rule, Subject: f.Subject, Message: f.Message})
		}
		for _, e := range res.Errors {
			if !broken[e.Rule] {
				broken[e.Rule] = true
				out.RuleErrors = append(out.RuleErrors, &agentpb.RuleError{Rule: e.Rule, Error: e.Error})
			}
		}
		out.Stacks = append(out.Stacks, p)
	}
	return out, ctx.Err()
}
