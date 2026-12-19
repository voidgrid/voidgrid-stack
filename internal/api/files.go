package api

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

type stackQuery struct {
	Host    string `query:"host" doc:"host ID"`
	Project string `query:"project"`
	Dir     string `query:"dir" doc:"the stack's directory, as listed"`
}

type filesOutput struct {
	Body struct {
		Files []fleet.FileInfo `json:"files"`
	}
}

type fileQuery struct {
	Host    string `query:"host" doc:"host ID"`
	Project string `query:"project"`
	Dir     string `query:"dir" doc:"the stack's directory, as listed"`
	File    string `query:"file" doc:"the file's name, as listed"`
}

type fileOutput struct{ Body fleet.Content }

type backupQuery struct {
	Host    string `query:"host" doc:"host ID"`
	Project string `query:"project"`
	Dir     string `query:"dir" doc:"the stack's directory, as listed"`
	File    string `query:"file" doc:"the file's name, as listed"`
	ID      string `query:"id" doc:"a copy's id, from the list"`
}

type backupsOutput struct {
	Body struct {
		Backups []fleet.BackupInfo `json:"backups"`
	}
}

type backupOutput struct{ Body fleet.BackupContent }

type fileChange struct {
	Host    string `json:"host" doc:"host ID"`
	Project string `json:"project"`
	Dir     string `json:"dir"`
	File    string `json:"file" doc:"the file's name, as listed"`
	Content string `json:"content" maxLength:"1048576"`
}

type previewInput struct{ Body fileChange }

type previewOutput struct{ Body fleet.Preview }

type saveInput struct {
	Body struct {
		Host      string `json:"host" doc:"host ID"`
		Project   string `json:"project"`
		Dir       string `json:"dir"`
		File      string `json:"file" doc:"the file's name, as listed"`
		Content   string `json:"content" maxLength:"1048576"`
		BaseHash  string `json:"base_hash" minLength:"1" doc:"the hash of the file when it was opened; a file that has changed since is not overwritten"`
		Apply     bool   `json:"apply,omitempty" doc:"also apply: recreate the services the plan names. Needs the plan and the confirmed flag the preview gave"`
		Plan      string `json:"plan,omitempty" doc:"the plan from the preview, for an apply"`
		Confirmed bool   `json:"confirmed,omitempty" doc:"the warnings of the preview are confirmed"`
	}
}

type saveOutput struct {
	Body struct {
		Hash string `json:"hash" doc:"of the file as saved"`
		Job  *job   `json:"job,omitempty" doc:"the apply, if one was asked for"`
	}
}

type applyInput struct {
	Body struct {
		Host      string `json:"host" doc:"host ID"`
		Project   string `json:"project"`
		Dir       string `json:"dir"`
		Plan      string `json:"plan" minLength:"1" doc:"the plan from a preview with no file"`
		Confirmed bool   `json:"confirmed,omitempty"`
	}
}

// writeScope guards what shows a file's content, which can hold secrets.
func writeScope(ctx context.Context) (auth.Principal, error) {
	p, _ := auth.From(ctx)
	if !p.Can(auth.ScopeWrite) {
		return p, huma.Error403Forbidden("this token lacks the write scope, which reading a file needs: it can hold secrets")
	}
	return p, nil
}

func registerFiles(api huma.API, service *auth.Service, fl *fleet.Fleet) {
	huma.Get(api, "/api/v1/stack-files", func(ctx context.Context, in *stackQuery) (*filesOutput, error) {
		files, err := fl.Files(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir})
		if err != nil {
			return nil, jobError(err)
		}
		out := &filesOutput{}
		out.Body.Files = files
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "read-stack-file", Method: "GET", Path: "/api/v1/stack-file",
		Summary: "Read a compose or env file of a stack", Description: "Needs the write scope as well as read: files can hold secrets.",
	}, func(ctx context.Context, in *fileQuery) (*fileOutput, error) {
		if _, err := writeScope(ctx); err != nil {
			return nil, err
		}
		c, err := fl.File(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir, File: in.File})
		if err != nil {
			return nil, jobError(err)
		}
		return &fileOutput{Body: c}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-stack-file-backups", Method: "GET", Path: "/api/v1/stack-file/backups",
		Summary: "List the copies the agent kept of a file, newest first", Description: "Needs the write scope as well as read.",
	}, func(ctx context.Context, in *fileQuery) (*backupsOutput, error) {
		if _, err := writeScope(ctx); err != nil {
			return nil, err
		}
		list, err := fl.Backups(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir, File: in.File})
		if err != nil {
			return nil, jobError(err)
		}
		out := &backupsOutput{}
		out.Body.Backups = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "read-stack-file-backup", Method: "GET", Path: "/api/v1/stack-file/backup",
		Summary: "Read a kept copy of a file", Description: "To restore it, save its content with the file's current hash. Needs the write scope as well as read.",
	}, func(ctx context.Context, in *backupQuery) (*backupOutput, error) {
		if _, err := writeScope(ctx); err != nil {
			return nil, err
		}
		b, err := fl.Backup(ctx, fleet.FileRef{HostID: in.Host, Project: in.Project, Dir: in.Dir, File: in.File}, in.ID)
		if err != nil {
			return nil, jobError(err)
		}
		return &backupOutput{Body: b}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "preview-stack-file", Method: "POST", Path: "/api/v1/stack-file/preview", MaxBodyBytes: 2 << 20,
		Summary: "Show what saving a change would do, writing nothing",
		Description: "Returns the diff, whether compose can read the files with the change, the services an apply would " +
			"recreate and the warnings. With an empty file it shows what applying the files as they are would do.",
	}, func(ctx context.Context, in *previewInput) (*previewOutput, error) {
		pv, err := fl.PreviewFile(ctx, fleet.FileRef{HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, File: in.Body.File}, in.Body.Content)
		if err != nil {
			return nil, jobError(err)
		}
		return &previewOutput{Body: pv}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "save-stack-file", Method: "PUT", Path: "/api/v1/stack-file", MaxBodyBytes: 2 << 20,
		Summary: "Save a file of a stack, and optionally apply",
		Description: "The agent keeps a copy of the file as it was. A file compose cannot read with the change is not " +
			"saved. Needs the exec scope too, as it changes what runs.",
	}, func(ctx context.Context, in *saveInput) (*saveOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		ref := fleet.FileRef{HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, File: in.Body.File}
		out := &saveOutput{}
		if in.Body.Apply {
			j, err := fl.SaveAndApply(ctx, ref, in.Body.Content, in.Body.BaseHash, fleet.JobRequest{
				HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Actor: p.Name, Plan: in.Body.Plan, Confirmed: in.Body.Confirmed,
			})
			if err != nil {
				return nil, jobError(err)
			}
			audit(ctx, service, p, "file.saved", j.HostName+" "+ref.Project+" "+ref.File)
			audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action)
			pj := publicJob(j)
			out.Body.Job = &pj
			return out, nil
		}
		hash, err := fl.SaveFile(ctx, ref, in.Body.Content, in.Body.BaseHash)
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "file.saved", ref.Project+" "+ref.File)
		out.Body.Hash = hash
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "apply-stack", Method: "POST", Path: "/api/v1/stack-apply", DefaultStatus: 202,
		Summary: "Recreate the services that differ from the stack's files, and only those",
		Description: "Takes the plan from a preview with no file. Refused if the stack is not as that plan saw it, or " +
			"if the plan warns and confirmed is not set. Runs as a job.",
	}, func(ctx context.Context, in *applyInput) (*jobOutput, error) {
		p, err := execScope(ctx)
		if err != nil {
			return nil, err
		}
		j, err := fl.Apply(ctx, fleet.JobRequest{
			HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, Actor: p.Name,
			Action: stacks.ActionApply, Plan: in.Body.Plan, Confirmed: in.Body.Confirmed,
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "job.started", j.HostName+" "+j.Project+" "+j.Action)
		return &jobOutput{Body: publicJob(j)}, nil
	})
}
