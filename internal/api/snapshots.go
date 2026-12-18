package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
)

type snapshotsOutput struct {
	Body struct {
		Snapshots []fleet.SnapshotInfo `json:"snapshots"`
	}
}

type snapshotInput struct {
	Host     string `query:"host" doc:"host ID"`
	Project  string `query:"project"`
	Dir      string `query:"dir" doc:"the stack's directory, as listed"`
	ID       string `query:"id" doc:"a snapshot's id, as listed"`
	Tail     int    `query:"tail" default:"0" minimum:"0" maximum:"100000" doc:"last lines; 0 for all"`
	Filter   string `query:"filter" maxLength:"256" doc:"only lines that contain this text, ignoring case"`
	Download bool   `query:"download" doc:"send as a file to save"`
}

func registerSnapshots(api huma.API, fl *fleet.Fleet) {
	huma.Register(api, huma.Operation{
		OperationID: "list-log-snapshots", Method: "GET", Path: "/api/v1/log-snapshots",
		Summary: "List the logs kept from before containers of a stack were removed or recreated",
		Description: "The agent keeps the last lines of each container's logs before down, redeploy, up, apply, an update " +
			"or a rollback removes or recreates it, and of the new container of an update that failed. Newest first.",
	}, func(ctx context.Context, in *stackQuery) (*snapshotsOutput, error) {
		list, err := fl.Snapshots(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir})
		if err != nil {
			return nil, jobError(err)
		}
		out := &snapshotsOutput{}
		out.Body.Snapshots = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "read-log-snapshot", Method: "GET", Path: "/api/v1/log-snapshot",
		Summary:   "Read kept logs as text, each line with its time",
		Responses: map[string]*huma.Response{"200": {Description: "Lines of text", Content: map[string]*huma.MediaType{"text/plain": {}}}},
	}, func(ctx context.Context, in *snapshotInput) (*huma.StreamResponse, error) {
		info, text, err := fl.Snapshot(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir}, in.ID, in.Filter, in.Tail)
		if err != nil {
			return nil, jobError(err)
		}
		return &huma.StreamResponse{Body: func(hc huma.Context) {
			hc.SetHeader("Content-Type", "text/plain; charset=utf-8")
			hc.SetHeader("Cache-Control", "no-store")
			if in.Download {
				hc.SetHeader("Content-Disposition", `attachment; filename="`+logName(in.Project, info.Container+"-"+info.Reason)+`"`)
			}
			hc.SetStatus(http.StatusOK)
			_, _ = hc.BodyWriter().Write([]byte(text))
		}}, nil
	})
}
