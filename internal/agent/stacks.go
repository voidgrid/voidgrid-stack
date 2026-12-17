package agent

import (
	"context"
	"math"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// newFinder reads compose files with the host's compose.
func newFinder(host Host) *stacks.Finder {
	client := docker.New(host.DockerSocket)
	return stacks.NewFinder(host.StackDirs, func(ctx context.Context, q stacks.Query) ([]byte, error) {
		return client.ComposeConfig(ctx, q.Dir, q.Project, q.Files, q.EnvFile)
	})
}

// ListStacks implements the Agent service.
func (s *service) ListStacks(ctx context.Context, _ *agentpb.ListStacksRequest) (*agentpb.ListStacksResponse, error) {
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &agentpb.ListStacksResponse{}
	for _, st := range s.finder.List(ctx, containers) {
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
		out.Stacks = append(out.Stacks, p)
	}
	return out, ctx.Err()
}
