package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/runner"
	"github.com/voidgrid/voidgrid-stack/internal/snapshots"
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
	agentpb.Action_ACTION_APPLY:    stacks.ActionApply,
	agentpb.Action_ACTION_UPDATE:   stacks.ActionUpdate,
	agentpb.Action_ACTION_ROLLBACK: stacks.ActionRollback,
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
	var args []string
	var remove []stacks.Container
	var recreated []string
	var run runner.Exec
	switch action {
	case stacks.ActionApply:
		args, remove, recreated, err = s.applyArgs(ctx, stack, req)
	case stacks.ActionUpdate, stacks.ActionRollback:
		run, err = s.updateJob(ctx, stack, req, action == stacks.ActionRollback)
	default:
		if args, err = stacks.Args(action, req.GetService(), stack); err != nil {
			err = status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if err != nil {
		return nil, err
	}
	query := stack.Query()
	if run == nil {
		run = func(ctx context.Context, out io.Writer) (int, error) {
			s.keepLogsBefore(ctx, stack, profiles, action, recreated, out)
			// A step that fails ends the job: the next would act on a stack that
			// is not as the plan left it.
			if len(args) > 0 {
				if code, err := s.compose.Run(ctx, query, profiles, args, out); err != nil || code != 0 {
					return code, err
				}
			}
			return s.removeContainers(ctx, remove, out), nil
		}
	}
	id, err := s.runner.Start(stack.Dir+"\x00"+stack.Project, jobTimeout, run)
	var busy *runner.BusyError
	switch {
	case errors.As(err, &busy):
		return nil, status.Error(codes.Aborted, busy.Error())
	case err != nil:
		slog.Error("start a job", "err", err)
		return nil, status.Error(codes.Internal, "could not start the job")
	}
	slog.Info("job started", "job", id, "stack", stack.Project, "dir", stack.Dir, "args", args, "remove", len(remove))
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

// removeContainers removes the containers of services the files no longer
// define, through the Engine and by ID: compose refuses a service that is not in
// its files. Volumes are never removed. It returns the job's exit status.
func (s *service) removeContainers(ctx context.Context, containers []stacks.Container, out io.Writer) int {
	engine := docker.New(s.host.DockerSocket)
	for _, c := range containers {
		if _, err := fmt.Fprintf(out, "removing container %s\n", c.Name); err != nil {
			return 1
		}
		if err := engine.RemoveContainer(ctx, c.ID); err != nil {
			_, _ = fmt.Fprintf(out, "could not remove %s: %v\n", c.Name, err)
			return 1
		}
	}
	return 0
}

// applyArgs works out what an apply does now and checks it is what the caller
// reviewed: the same services, made from the same configuration. A stack that
// changed meanwhile, in its files or in what runs, is not applied. It returns
// the compose arguments that recreate services, and the containers to remove.
func (s *service) applyArgs(ctx context.Context, st stacks.Stack, req *agentpb.StartJobRequest) (args []string, remove []stacks.Container, recreated []string, err error) {
	if req.GetService() != "" {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "an apply is for the whole stack")
	}
	if req.GetPlan() == "" {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "an apply needs the plan that was reviewed")
	}
	p := s.compute(ctx, st, req.GetProfiles(), nil)
	if p.nextErr != nil {
		return nil, nil, nil, status.Errorf(codes.FailedPrecondition, "compose cannot read the stack's files: %s", shorten(p.nextErr.Error()))
	}
	if p.plan.ID != req.GetPlan() {
		return nil, nil, nil, status.Error(codes.FailedPrecondition, "the stack has changed since the plan was made: review it again")
	}
	if len(p.plan.Unset) > 0 && !req.GetConfirmed() {
		return nil, nil, nil, status.Errorf(codes.InvalidArgument, "these variables are not set, and compose fills in blanks: %s. Confirm to go on", strings.Join(p.plan.Unset, ", "))
	}
	gone := p.plan.ToRemove()
	if len(gone) > 0 && !req.GetConfirmed() {
		return nil, nil, nil, status.Errorf(codes.InvalidArgument, "the files no longer define %s, and applying removes their containers. Confirm to go on", strings.Join(gone, ", "))
	}
	for _, svc := range st.Service {
		if slices.Contains(gone, svc.Name) {
			remove = append(remove, svc.Containers...)
		}
	}
	if up := p.plan.ToUp(); len(up) > 0 || len(remove) == 0 {
		if args, err = stacks.ApplyArgs(up); err != nil {
			return nil, nil, nil, status.Error(codes.InvalidArgument, err.Error())
		}
		recreated = up
	}
	return args, remove, append(recreated, gone...), nil
}

// keepLogsBefore keeps the logs of the containers the action is about to remove
// or recreate.
func (s *service) keepLogsBefore(ctx context.Context, st stacks.Stack, profiles []string, action stacks.Action, recreated []string, out io.Writer) {
	switch action {
	case stacks.ActionDown:
		s.keepLogs(ctx, st, nil, true, snapshots.ReasonDown, out)
	case stacks.ActionRedeploy:
		s.keepLogs(ctx, st, nil, true, snapshots.ReasonRedeploy, out)
	case stacks.ActionApply:
		s.keepLogs(ctx, st, recreated, false, snapshots.ReasonApply, out)
	case stacks.ActionUp:
		// Up recreates what differs from the files, if anything.
		if p := s.compute(ctx, st, profiles, nil); p.nextErr == nil {
			s.keepLogs(ctx, st, p.plan.ToUp(), false, snapshots.ReasonUp, out)
		}
	}
}
