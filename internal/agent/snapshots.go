package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/snapshots"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

func (s *service) snapshotStore() snapshots.Store {
	return snapshots.Store{Root: filepath.Join(s.agent.dir, "logs")}
}

// keepLogs saves the last lines of the logs of the stack's containers of the
// services, or of all of them, before something removes or recreates them. It
// never fails the job: logs that cannot be kept are said so in its output.
func (s *service) keepLogs(ctx context.Context, st stacks.Stack, services []string, all bool, reason string, out io.Writer) {
	if !all && len(services) == 0 {
		return
	}
	engine := s.engine()
	containers, err := engine.ComposeContainers(ctx)
	if err != nil {
		s.say(out, "could not keep the logs: %v", err)
		return
	}
	store, key := s.snapshotStore(), s.stackKey(st)
	now := time.Now().UTC()
	for _, c := range containers {
		svc := c.Labels["com.docker.compose.service"]
		if c.Labels["com.docker.compose.project"] != st.Project || c.Labels["com.docker.compose.project.working_dir"] != st.Dir ||
			c.Labels["com.docker.compose.oneoff"] == "True" || !all && !slices.Contains(services, svc) {
			continue
		}
		name := strings.TrimPrefix(firstName(c), "/")
		lctx, cancel := context.WithTimeout(ctx, time.Minute)
		logs, err := engine.ContainerLogs(lctx, c.ID, snapshots.MaxLines, snapshots.MaxBytes)
		cancel()
		switch {
		case errors.Is(err, docker.ErrNoLogs):
			s.say(out, "%s keeps no logs (its logging driver is none)", name)
			continue
		case err != nil:
			s.say(out, "could not read the logs of %s: %v", name, err)
			continue
		}
		logs = snapshots.Tail(logs, snapshots.MaxLines, snapshots.MaxBytes)
		if len(logs) == 0 {
			continue
		}
		if err := store.Save(key, snapshots.Snapshot{Service: svc, Container: name, Reason: reason, At: now}, logs); err != nil {
			s.say(out, "could not keep the logs of %s: %v", name, err)
			continue
		}
		s.say(out, "kept the last lines of the logs of %s", name)
	}
}

func protoSnapshot(sn snapshots.Snapshot) *agentpb.SnapshotInfo {
	return &agentpb.SnapshotInfo{Id: sn.ID, Service: sn.Service, Container: sn.Container, Reason: sn.Reason, AtUnix: sn.At.Unix(), Size: sn.Size}
}

// ListSnapshots implements the Agent service.
func (s *service) ListSnapshots(ctx context.Context, req *agentpb.SnapshotsRequest) (*agentpb.ListSnapshotsResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	list, err := s.snapshotStore().List(s.stackKey(st))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the kept logs: %v", err)
	}
	out := &agentpb.ListSnapshotsResponse{}
	for _, sn := range list {
		out.Snapshots = append(out.Snapshots, protoSnapshot(sn))
	}
	return out, nil
}

// ReadSnapshot implements the Agent service.
func (s *service) ReadSnapshot(ctx context.Context, req *agentpb.ReadSnapshotRequest) (*agentpb.ReadSnapshotResponse, error) {
	if len(req.GetFilter()) > maxFilter {
		return nil, status.Error(codes.InvalidArgument, "the filter is too long")
	}
	if req.GetTail() < 0 || req.GetTail() > stacks.MaxTail {
		return nil, status.Errorf(codes.InvalidArgument, "tail must be from 0 to %d", stacks.MaxTail)
	}
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	store, key := s.snapshotStore(), s.stackKey(st)
	list, err := store.List(key)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the kept logs: %v", err)
	}
	i := slices.IndexFunc(list, func(sn snapshots.Snapshot) bool { return sn.ID == req.GetId() })
	if i < 0 {
		return nil, status.Error(codes.InvalidArgument, "the stack has no such kept logs")
	}
	content, err := store.Read(key, req.GetId())
	if errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.InvalidArgument, "the stack has no such kept logs")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read the kept logs: %v", err)
	}
	return &agentpb.ReadSnapshotResponse{
		Snapshot: protoSnapshot(list[i]), Content: snapshots.Select(content, req.GetFilter(), int(req.GetTail())),
	}, nil
}
