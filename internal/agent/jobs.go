package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/runner"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// jobTimeout cuts off a job that never ends.
const jobTimeout = 30 * time.Minute

const maxProfiles = 20

var actions = map[agentpb.Action]stacks.Action{
	agentpb.Action_ACTION_UP:       stacks.ActionUp,
	agentpb.Action_ACTION_DOWN:     stacks.ActionDown,
	agentpb.Action_ACTION_STOP:     stacks.ActionStop,
	agentpb.Action_ACTION_START:    stacks.ActionStart,
	agentpb.Action_ACTION_RESTART:  stacks.ActionRestart,
	agentpb.Action_ACTION_PULL:     stacks.ActionPull,
	agentpb.Action_ACTION_REDEPLOY: stacks.ActionRedeploy,
}

func newID() (string, error) {
	b := make([]byte, 8)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// StartJob implements the Agent service.
func (s *service) StartJob(ctx context.Context, req *agentpb.StartJobRequest) (*agentpb.StartJobResponse, error) {
	action, ok := actions[req.GetAction()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unknown action")
	}
	profiles := req.GetProfiles()
	if len(profiles) > maxProfiles {
		return nil, status.Error(codes.InvalidArgument, "too many profiles")
	}
	for _, p := range profiles {
		if !stacks.ValidProfile(p) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid profile name %q", p)
		}
	}
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	stack, found := s.finder.Find(ctx, containers, req.GetProject(), req.GetDir())
	if !found {
		return nil, status.Error(codes.NotFound, "this agent has no such stack in its stack directories")
	}
	args, err := stacks.Args(action, req.GetService(), stack)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	query := stack.Query()
	id, err := s.runner.Start(stack.Dir+"\x00"+stack.Project, jobTimeout, func(ctx context.Context, out io.Writer) (int, error) {
		return s.compose.Run(ctx, query, profiles, args, out)
	})
	var busy *runner.BusyError
	switch {
	case errors.As(err, &busy):
		return nil, status.Error(codes.Aborted, busy.Error())
	case err != nil:
		slog.Error("start a job", "err", err)
		return nil, status.Error(codes.Internal, "could not start the job")
	}
	slog.Info("job started", "job", id, "stack", stack.Project, "dir", stack.Dir, "args", args)
	return &agentpb.StartJobResponse{JobId: id}, nil
}

// WatchJob implements the Agent service.
func (s *service) WatchJob(req *agentpb.WatchJobRequest, stream grpc.ServerStreamingServer[agentpb.JobEvent]) error {
	err := s.runner.Watch(stream.Context(), req.GetJobId(), req.GetFromOffset(), func(e runner.Event) error {
		return stream.Send(&agentpb.JobEvent{
			Offset: e.Offset, Data: e.Data, Done: e.Done, ExitCode: int32(max(math.MinInt32, min(e.Exit, math.MaxInt32))), Error: e.Err,
		})
	})
	if errors.Is(err, runner.ErrUnknown) {
		return status.Error(codes.NotFound, "this agent does not know that job")
	}
	return err
}
