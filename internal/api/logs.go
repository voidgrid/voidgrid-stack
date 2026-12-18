package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

type logsInput struct {
	Host     string `query:"host" doc:"host ID"`
	Project  string `query:"project"`
	Dir      string `query:"dir" doc:"the stack's directory, as listed"`
	Service  string `query:"service" doc:"one service of the stack; all of them if empty"`
	Tail     int    `query:"tail" default:"200" minimum:"0" maximum:"100000" doc:"last lines per container; 0 for all"`
	Since    string `query:"since" maxLength:"64" doc:"an RFC 3339 time, or how long ago, such as 15m, 2h or 1d"`
	Until    string `query:"until" maxLength:"64" doc:"as since"`
	Follow   bool   `query:"follow" doc:"keep the response open and send new lines as they come"`
	Filter   string `query:"filter" maxLength:"256" doc:"only lines that contain this text, ignoring case"`
	Download bool   `query:"download" doc:"send as a file to save"`
}

// ParseWhen reads a time that is either RFC 3339 or how long before now.
func ParseWhen(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n >= 0 && n <= 3650 {
			return now.AddDate(0, 0, -n), nil
		}
	} else if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("%w: %q is neither an RFC 3339 time nor a time ago such as 15m or 1d", fleet.ErrInvalid, s)
}

func registerLogs(api huma.API, fl *fleet.Fleet) {
	huma.Register(api, huma.Operation{
		OperationID: "stack-logs", Method: "GET", Path: "/api/v1/logs",
		Summary: "Read the logs of a stack or one of its services as text, each line with its time",
		Description: "Works for a stack that is down as long as Docker still has its stopped containers. " +
			"With follow the response stays open until the caller disconnects.",
		Responses: map[string]*huma.Response{"200": {Description: "Lines of text", Content: map[string]*huma.MediaType{"text/plain": {}}}},
	}, func(ctx context.Context, in *logsInput) (*huma.StreamResponse, error) {
		now := time.Now()
		since, err := ParseWhen(in.Since, now)
		if err != nil {
			return nil, jobError(err)
		}
		until, err := ParseWhen(in.Until, now)
		if err != nil {
			return nil, jobError(err)
		}
		if in.Follow && !until.IsZero() {
			return nil, huma.Error422UnprocessableEntity("follow and until cannot be used together")
		}
		stream, err := fl.OpenLogs(ctx, fleet.LogRequest{
			HostID: in.Host, Project: in.Project, Dir: in.Dir, Service: in.Service, Filter: in.Filter,
			LogOptions: stacks.LogOptions{Tail: in.Tail, Since: since, Until: until, Follow: in.Follow},
		})
		if err != nil {
			return nil, jobError(err)
		}
		return &huma.StreamResponse{Body: func(hc huma.Context) {
			defer stream.Close()
			hc.SetHeader("Content-Type", "text/plain; charset=utf-8")
			hc.SetHeader("Cache-Control", "no-store")
			hc.SetHeader("X-Accel-Buffering", "no") // a proxy must not hold lines back
			if in.Download {
				hc.SetHeader("Content-Disposition", `attachment; filename="`+logName(in.Project, in.Service)+`"`)
			}
			copyLogs(hc.BodyWriter(), stream)
		}}, nil
	})
}

// copyLogs sends the lines as they come, until the logs end, the caller goes
// away or the agent cuts them off, which it says in a last line.
func copyLogs(w io.Writer, stream *fleet.LogStream) {
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	for {
		data, err := stream.Next()
		if len(data) > 0 {
			if _, werr := w.Write(data); werr != nil {
				return
			}
		}
		if err == nil {
			flush()
			continue
		}
		if !errors.Is(err, io.EOF) {
			_, _ = fmt.Fprintf(w, "-- the logs ended early: %s\n", err)
		}
		flush()
		return
	}
}

// logName is a file name for a download, from the stack and service names,
// which the agent has checked against the files.
func logName(project, service string) string {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r
			}
			return '_'
		}, s)
	}
	name := clean(project)
	if service != "" {
		name += "-" + clean(service)
	}
	return name + ".log"
}
