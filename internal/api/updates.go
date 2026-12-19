package api

import (
	"context"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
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

type availableOutput struct {
	Body struct {
		Stacks []fleet.AvailableStack `json:"stacks"`
	}
}

type batchInput struct {
	Body struct {
		Stacks []struct {
			Host    string `json:"host" doc:"host ID"`
			Project string `json:"project"`
			Dir     string `json:"dir"`
		} `json:"stacks" minItems:"1" maxItems:"50"`
	}
}

type batchOutput struct{ Body fleet.Batch }

type batchesOutput struct {
	Body struct {
		Batches []fleet.Batch `json:"batches"`
	}
}

type ingressInput struct {
	Body struct {
		Host    string `json:"host" doc:"host ID"`
		Project string `json:"project"`
		Dir     string `json:"dir"`
		Ingress bool   `json:"ingress"`
	}
}

func registerUpdates(api huma.API, service *auth.Service, fl *fleet.Fleet, db *store.Store) {
	huma.Get(api, "/api/v1/updates", func(ctx context.Context, _ *struct{}) (*availableOutput, error) {
		list, err := fl.Available(ctx)
		if err != nil {
			return nil, jobError(err)
		}
		out := &availableOutput{}
		out.Body.Stacks = append([]fleet.AvailableStack{}, list...)
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "start-update-batch", Method: "POST", Path: "/api/v1/update-batches", DefaultStatus: 202,
		Summary: "Update the services with a new image in several stacks, one at a time",
		Description: "Takes stacks that had an update at the last check (see updates). Only services whose tag now points " +
			"to another image are updated; a later tag is updated by itself. Stacks marked as ingress go last. A stack that " +
			"differs from its files or uses unset variables is skipped. If an update fails or is put back, the batch stops " +
			"and the rest are not run. One batch at a time. The batch is kept in memory: the jobs it started are not.",
	}, func(ctx context.Context, in *batchInput) (*batchOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		var refs []fleet.FileRef
		for _, s := range in.Body.Stacks {
			refs = append(refs, fleet.FileRef{HostID: s.Host, Project: s.Project, Dir: s.Dir})
		}
		b, err := fl.StartBatch(ctx, p.Name, refs, func(j store.Job) {
			audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action+" "+j.Service)
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "batch.started", b.ID+" "+strconv.Itoa(len(b.Items))+" stacks")
		return &batchOutput{Body: b}, nil
	})

	huma.Get(api, "/api/v1/update-batches", func(context.Context, *struct{}) (*batchesOutput, error) {
		out := &batchesOutput{}
		out.Body.Batches = fl.Batches()
		return out, nil
	})

	huma.Get(api, "/api/v1/update-batches/{id}", func(_ context.Context, in *struct {
		ID string `path:"id"`
	},
	) (*batchOutput, error) {
		b, ok := fl.BatchByID(in.ID)
		if !ok {
			return nil, huma.Error404NotFound("no such batch")
		}
		return &batchOutput{Body: b}, nil
	})

	huma.Put(api, "/api/v1/stack-ingress", func(ctx context.Context, in *ingressInput) (*struct{}, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		if err := SetIngress(ctx, db, fl, in.Body.Host, in.Body.Dir, in.Body.Project, in.Body.Ingress); err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "stack.ingress", in.Body.Project+" "+strconv.FormatBool(in.Body.Ingress))
		return nil, nil
	})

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

// SetIngress marks a stack that the host lists as ingress, or not.
func SetIngress(ctx context.Context, db *store.Store, fl *fleet.Fleet, host, dir, project string, ingress bool) error {
	list, err := fl.Stacks(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(h fleet.HostStacks) bool {
		return h.Host.ID == host && slices.ContainsFunc(h.Stacks, func(s stacks.Stack) bool { return s.Dir == dir && s.Project == project })
	}) {
		return fleet.ErrNoStack
	}
	return db.SetStackIngress(ctx, host, dir, project, ingress)
}
