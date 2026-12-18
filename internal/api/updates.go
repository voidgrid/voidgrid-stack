package api

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

type updatesOutput struct{ Body fleet.Updates }

type updateInput struct {
	Body struct {
		Host      string `json:"host" doc:"host ID"`
		Project   string `json:"project"`
		Dir       string `json:"dir"`
		Service   string `json:"service"`
		Plan      string `json:"plan" minLength:"1" doc:"the plan from the check: plan for the image the tag points to, tag_plan with use_tag"`
		UseTag    bool   `json:"use_tag,omitempty" doc:"take the newer tag, editing the image line in the compose file"`
		Confirmed bool   `json:"confirmed,omitempty" doc:"the stack differs from its files, or uses variables that are not set: go on"`
	}
}

type rollbackInput struct {
	Body struct {
		Host    string `json:"host" doc:"host ID"`
		Project string `json:"project"`
		Dir     string `json:"dir"`
		Service string `json:"service"`
	}
}

func registerUpdates(api huma.API, service *auth.Service, fl *fleet.Fleet) {
	huma.Register(api, huma.Operation{
		OperationID: "check-stack-updates", Method: "GET", Path: "/api/v1/stack-updates",
		Summary: "Ask the registries what they have for the images of a stack",
		Description: "Anonymous requests to each image's registry, made by the host's agent. Changes nothing. " +
			"Each service says whether its tag now points to another image, whether the host has pulled a newer image " +
			"than the container runs, and which later version of the tag exists.",
	}, func(ctx context.Context, in *stackQuery) (*updatesOutput, error) {
		u, err := fl.CheckUpdates(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir})
		if err != nil {
			return nil, jobError(err)
		}
		return &updatesOutput{Body: u}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "update-stack-service", Method: "POST", Path: "/api/v1/stack-update", DefaultStatus: 202,
		Summary: "Update one service's image, going back if the new one is not healthy",
		Description: "Takes the plan from a check. Refused if the image or the registry has changed since. Pulls, " +
			"recreates the service and those that share its network, and waits for it to run; if it does not, puts the " +
			"previous image back. With use_tag the compose file is edited, a copy kept. Runs as a job.",
	}, func(ctx context.Context, in *updateInput) (*jobOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		j, err := fl.Update(ctx, fleet.JobRequest{
			HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, Service: in.Body.Service, Actor: p.Name,
			Action: stacks.ActionUpdate, Plan: in.Body.Plan, UseTag: in.Body.UseTag, Confirmed: in.Body.Confirmed,
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action+" "+j.Service)
		return &jobOutput{Body: publicJob(j)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "rollback-stack-service", Method: "POST", Path: "/api/v1/stack-rollback", DefaultStatus: 202,
		Summary: "Go back to the image the service's last update replaced",
		Description: "Needs the previous image to still be on the host, and a compose file the update edited to be as " +
			"the update left it. Runs as a job.",
	}, func(ctx context.Context, in *rollbackInput) (*jobOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		j, err := fl.Rollback(ctx, fleet.JobRequest{
			HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, Service: in.Body.Service, Actor: p.Name,
			Action: stacks.ActionRollback,
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action+" "+j.Service)
		return &jobOutput{Body: publicJob(j)}, nil
	})
}
