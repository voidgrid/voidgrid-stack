package agent

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

const (
	// maxFilter is the longest filter text accepted.
	maxFilter = 256
	// maxLine is the longest line kept whole; a longer one is cut there.
	maxLine = 256 << 10
	// batchSize is when a batch of lines is sent without waiting for the end of
	// what compose printed.
	batchSize = 32 << 10
)

// Logs implements the Agent service. Like a job it runs `docker compose` on the
// stack's own files, found again here, so it works for a stack that is down as
// long as Docker still has its stopped containers.
func (s *service) Logs(req *agentpb.LogsRequest, stream grpc.ServerStreamingServer[agentpb.LogEvent]) error {
	ctx := stream.Context()
	profiles := req.GetProfiles()
	if len(profiles) > maxProfiles {
		return status.Error(codes.InvalidArgument, "too many profiles")
	}
	for _, p := range profiles {
		if !stacks.ValidProfile(p) {
			return status.Errorf(codes.InvalidArgument, "invalid profile name %q", p)
		}
	}
	if len(req.GetFilter()) > maxFilter {
		return status.Error(codes.InvalidArgument, "the filter is too long")
	}
	opts := stacks.LogOptions{Tail: int(req.GetTail()), Follow: req.GetFollow()}
	if n := req.GetSinceUnixNano(); n != 0 {
		opts.Since = time.Unix(0, n)
	}
	if n := req.GetUntilUnixNano(); n != 0 {
		opts.Until = time.Unix(0, n)
	}
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	stack, found := s.finder.Find(ctx, containers, req.GetProject(), req.GetDir())
	if !found {
		return status.Error(codes.NotFound, "this agent has no such stack in its stack directories")
	}
	args, err := stacks.LogArgs(opts, req.GetService(), stack)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	// An empty first event says the request is accepted, so the caller can tell
	// a refused request from a stack with no lines yet, which may stay silent
	// for as long as a follow lasts.
	if err := stream.Send(&agentpb.LogEvent{}); err != nil {
		return err
	}
	w := &lineWriter{filter: strings.ToLower(req.GetFilter()), send: func(b []byte) error {
		return stream.Send(&agentpb.LogEvent{Data: b})
	}}
	exit, err := s.compose.Run(ctx, stack.Query(), profiles, args, w)
	if ctx.Err() != nil {
		return nil // the caller went away, which is how a follow ends
	}
	if werr := w.close(); werr != nil {
		return werr
	}
	switch {
	case err != nil:
		return stream.Send(&agentpb.LogEvent{Error: err.Error()})
	case exit != 0:
		return stream.Send(&agentpb.LogEvent{Error: fmt.Sprintf("docker compose logs exited with status %d", exit)})
	}
	return nil
}

// lineWriter turns what compose prints into whole lines, keeps those that
// contain the filter and passes them on in batches. Once a send has failed it
// stops sending and keeps the error.
type lineWriter struct {
	filter  string // lower case; empty keeps every line
	send    func([]byte) error
	partial []byte
	batch   []byte
	err     error
}

// Write implements io.Writer. It never fails, so compose keeps running until
// the context ends it; the send error is returned by close.
func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	if w.err != nil {
		return n, nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.partial = append(w.partial, p...)
			for len(w.partial) >= maxLine {
				w.line(w.partial[:maxLine])
				w.partial = w.partial[:copy(w.partial, w.partial[maxLine:])]
			}
			break
		}
		if len(w.partial) > 0 {
			w.partial = append(w.partial, p[:i]...)
			w.line(w.partial)
			w.partial = w.partial[:0]
		} else {
			w.line(p[:i])
		}
		p = p[i+1:]
	}
	w.flush()
	return n, nil
}

func (w *lineWriter) line(l []byte) {
	if w.filter != "" && !strings.Contains(strings.ToLower(string(l)), w.filter) {
		return
	}
	w.batch = append(w.batch, l...)
	w.batch = append(w.batch, '\n')
	if len(w.batch) >= batchSize {
		w.flush()
	}
}

func (w *lineWriter) flush() {
	if len(w.batch) == 0 || w.err != nil {
		return
	}
	w.err = w.send(w.batch)
	w.batch = w.batch[:0]
}

// close sends what is left, an unfinished last line included, and returns the
// first error a send had.
func (w *lineWriter) close() error {
	if len(w.partial) > 0 {
		w.line(w.partial)
		w.partial = nil
	}
	w.flush()
	return w.err
}
