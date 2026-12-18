package api

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type job struct {
	ID         string     `json:"id"`
	HostID     string     `json:"host_id"`
	Host       string     `json:"host"`
	Project    string     `json:"project"`
	Dir        string     `json:"dir"`
	Service    string     `json:"service,omitempty"`
	Action     string     `json:"action"`
	Actor      string     `json:"actor"`
	Status     string     `json:"status" doc:"running, succeeded, failed or lost"`
	ExitCode   int        `json:"exit_code"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func publicJob(j store.Job) job {
	out := job{
		ID: j.ID, HostID: j.HostID, Host: j.HostName, Project: j.Project, Dir: j.Dir, Service: j.Service,
		Action: j.Action, Actor: j.Actor, Status: j.Status, ExitCode: j.ExitCode, Error: j.Error, StartedAt: j.StartedAt,
	}
	if !j.FinishedAt.IsZero() {
		out.FinishedAt = &j.FinishedAt
	}
	return out
}

type startJobInput struct {
	Body struct {
		Host    string `json:"host" doc:"host ID"`
		Project string `json:"project"`
		Dir     string `json:"dir" doc:"the stack's directory, as listed"`
		Action  string `json:"action" enum:"up,down,stop,start,restart,pull,redeploy"`
		Service string `json:"service,omitempty" doc:"for start, stop, restart and pull on one service"`
	}
}

type jobOutput struct{ Body job }

type jobsOutput struct {
	Body struct {
		Jobs []job `json:"jobs"`
	}
}

type outputInput struct {
	ID   string `path:"id"`
	From int64  `query:"from" minimum:"0" doc:"position to read from; use next from the last answer"`
}

type outputOutput struct {
	Body struct {
		Job    job    `json:"job"`
		Output string `json:"output"`
		Next   int64  `json:"next"`
	}
}

type profilesInput struct {
	Body struct {
		Host     string   `json:"host"`
		Project  string   `json:"project"`
		Dir      string   `json:"dir"`
		Profiles []string `json:"profiles" maxItems:"20"`
	}
}

// Actions can change what runs on a host, so they take the exec scope as well as write.
func execScope(ctx context.Context) (auth.Principal, error) {
	p, _ := auth.From(ctx)
	if !p.Can(auth.ScopeExec) {
		return p, huma.Error403Forbidden("this token lacks the exec scope")
	}
	return p, nil
}

func jobError(err error) error {
	switch {
	case errors.Is(err, fleet.ErrBusy), errors.Is(err, fleet.ErrChanged):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, fleet.ErrConfirm):
		return huma.Error428PreconditionRequired(err.Error())
	case errors.Is(err, fleet.ErrNoStack), errors.Is(err, fleet.ErrNoHost), errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, fleet.ErrInvalid):
		return huma.Error422UnprocessableEntity(err.Error())
	case errors.Is(err, fleet.ErrAgent):
		return huma.Error502BadGateway(err.Error())
	}
	return internal(err)
}

func registerJobs(api huma.API, service *auth.Service, db *store.Store, fl *fleet.Fleet) {
	huma.Register(api, huma.Operation{
		OperationID: "start-job", Method: "POST", Path: "/api/v1/jobs", DefaultStatus: 202,
		Summary: "Run an action on a stack, in the background",
	}, func(ctx context.Context, in *startJobInput) (*jobOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		j, err := fl.StartJob(ctx, fleet.JobRequest{
			HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir,
			Action: stacks.Action(in.Body.Action), Service: in.Body.Service, Actor: p.Name,
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action+" "+j.Service)
		return &jobOutput{Body: publicJob(j)}, nil
	})

	huma.Get(api, "/api/v1/jobs", func(ctx context.Context, _ *struct{}) (*jobsOutput, error) {
		list, err := db.Jobs(ctx, 50)
		if err != nil {
			return nil, internal(err)
		}
		out := &jobsOutput{}
		out.Body.Jobs = []job{}
		for _, j := range list {
			out.Body.Jobs = append(out.Body.Jobs, publicJob(j))
		}
		return out, nil
	})

	huma.Get(api, "/api/v1/jobs/{id}", func(ctx context.Context, in *outputInput) (*outputOutput, error) {
		j, output, next, err := fl.Output(ctx, in.ID, in.From)
		if err != nil {
			return nil, jobError(err)
		}
		out := &outputOutput{}
		out.Body.Job, out.Body.Output, out.Body.Next = publicJob(j), output, next
		return out, nil
	})

	huma.Put(api, "/api/v1/stack-profiles", func(ctx context.Context, in *profilesInput) (*struct{}, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		if err := SetProfiles(ctx, db, fl, in.Body.Host, in.Body.Dir, in.Body.Project, in.Body.Profiles); err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "stack.profiles", in.Body.Project)
		return nil, nil
	})
}

// SetProfiles chooses the compose profiles for a stack that the host lists.
func SetProfiles(ctx context.Context, db *store.Store, fl *fleet.Fleet, host, dir, project string, profiles []string) error {
	for _, name := range profiles {
		if !stacks.ValidProfile(name) {
			return errors.Join(fleet.ErrInvalid, errors.New("invalid profile name "+name))
		}
	}
	profiles = slices.Compact(slices.Sorted(slices.Values(profiles)))
	list, err := fl.Stacks(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(h fleet.HostStacks) bool {
		return h.Host.ID == host && slices.ContainsFunc(h.Stacks, func(s stacks.Stack) bool { return s.Dir == dir && s.Project == project })
	}) {
		return fleet.ErrNoStack
	}
	return db.SetStackProfiles(ctx, host, dir, project, profiles)
}
