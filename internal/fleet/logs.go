package fleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// LogRequest says which logs of a stack to read.
type LogRequest struct {
	HostID  string
	Project string
	Dir     string
	Service string
	stacks.LogOptions
	// Filter keeps only lines that contain it, ignoring case.
	Filter string
}

// LogStream is a stack's logs coming from its agent.
type LogStream struct {
	stream grpc.ServerStreamingClient[agentpb.LogEvent]
	cancel context.CancelFunc
	conn   *grpc.ClientConn
}

// OpenLogs asks the host's agent for the logs. It returns once the agent has
// accepted the request, which is before the first line. Close the stream when
// done, and with it a follow.
func (f *Fleet) OpenLogs(ctx context.Context, req LogRequest) (*LogStream, error) {
	h, err := f.db.Host(ctx, req.HostID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoHost
	}
	if err != nil {
		return nil, err
	}
	profiles, err := f.db.StackProfiles(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	out := &LogStream{cancel: cancel, conn: conn}
	r := &agentpb.LogsRequest{
		Project: req.Project, Dir: req.Dir, Service: req.Service, Profiles: profiles[[2]string{req.Dir, req.Project}],
		Tail: int32(max(0, min(req.Tail, math.MaxInt32))), Follow: req.Follow, Filter: req.Filter,
	}
	if !req.Since.IsZero() {
		r.SinceUnixNano = req.Since.UnixNano()
	}
	if !req.Until.IsZero() {
		r.UntilUnixNano = req.Until.UnixNano()
	}
	stream, err := agentpb.NewAgentClient(conn).Logs(ctx, r)
	if err == nil {
		// The agent's first event, which is empty, says it accepted the request.
		// A refused one ends the stream with an error here instead.
		_, err = stream.Recv()
	}
	switch status.Code(err) {
	case codes.OK:
	case codes.NotFound:
		out.Close()
		return nil, ErrNoStack
	case codes.InvalidArgument:
		out.Close()
		return nil, fmt.Errorf("%w: %s", ErrInvalid, status.Convert(err).Message())
	default:
		out.Close()
		return nil, fmt.Errorf("%w: %s", ErrAgent, status.Convert(err).Message())
	}
	out.stream = stream
	return out, nil
}

// Next returns the next lines, io.EOF at the end of the logs, or the error that
// cut them off, which is the agent's own if it could not read to the end.
func (s *LogStream) Next() ([]byte, error) {
	for {
		ev, err := s.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			return nil, errors.New(status.Convert(err).Message())
		}
		if ev.GetError() != "" {
			return ev.GetData(), errors.New(ev.GetError())
		}
		if len(ev.GetData()) > 0 {
			return ev.GetData(), nil
		}
	}
}

// Close ends the stream and its connection.
func (s *LogStream) Close() {
	s.cancel()
	if err := s.conn.Close(); err != nil {
		slog.Debug("close the connection to a host", "err", err)
	}
}
