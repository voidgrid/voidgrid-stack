package api

import (
	"context"
	"errors"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type rulesOutput struct {
	Body struct {
		Rules []rules.Rule `json:"rules"`
	}
}

type ruleBody struct {
	Title   string      `json:"title" minLength:"1" maxLength:"120"`
	Scope   rules.Scope `json:"scope" enum:"service,stack,files,container" doc:"what the check is made against: each service, the stack, its compose file names, or each container"`
	Check   string      `json:"check" minLength:"1" maxLength:"2000" doc:"a CEL expression that is true when the stack complies. A service rule sees name, service and config; a stack rule config; a files rule files and config; a container rule container (name, service, log_driver, log_options)"`
	Message string      `json:"message" minLength:"1" maxLength:"300" doc:"what a finding says"`
	Enabled bool        `json:"enabled"`
}

type ruleInput struct {
	ID   string   `path:"id" pattern:"^[a-z0-9][a-z0-9-]{0,63}$"`
	Body ruleBody `json:"body"`
}

type ruleIDInput struct {
	ID string `path:"id" pattern:"^[a-z0-9][a-z0-9-]{0,63}$"`
}

type checkRuleOutput struct {
	Body struct {
		Valid bool   `json:"valid"`
		Error string `json:"error,omitempty"`
	}
}

type waiverJSON struct {
	ID        string     `json:"id"`
	Rule      string     `json:"rule"`
	Title     string     `json:"title,omitempty"`
	Service   string     `json:"service,omitempty" doc:"empty for the whole stack"`
	Reason    string     `json:"reason"`
	Actor     string     `json:"actor"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Status    string     `json:"status,omitempty" doc:"active, expired, or unmatched when nothing it covers is found now"`
}

func publicWaiver(w store.Waiver, title, status string) waiverJSON {
	out := waiverJSON{ID: w.ID, Rule: w.Rule, Title: title, Service: w.Service, Reason: w.Reason, Actor: w.Actor, CreatedAt: w.CreatedAt, Status: status}
	if !w.ExpiresAt.IsZero() {
		t := w.ExpiresAt
		out.ExpiresAt = &t
	}
	return out
}

type waiversOutput struct {
	Body struct {
		Waivers []waiverJSON `json:"waivers"`
	}
}

type waiveInput struct {
	Body struct {
		Host      string     `json:"host" doc:"host ID"`
		Project   string     `json:"project"`
		Dir       string     `json:"dir"`
		Rule      string     `json:"rule"`
		Service   string     `json:"service,omitempty" doc:"waive for this service only; empty for the whole stack"`
		Reason    string     `json:"reason" minLength:"1" maxLength:"500"`
		ExpiresAt *time.Time `json:"expires_at,omitempty" doc:"when the waiver ends; none means never"`
	}
}

type waiverOutput struct{ Body waiverJSON }

type waiverIDInput struct {
	ID string `path:"id"`
}

func registerRules(api huma.API, service *auth.Service, fl *fleet.Fleet) {
	huma.Get(api, "/api/v1/rules", func(ctx context.Context, _ *struct{}) (*rulesOutput, error) {
		rs, err := fl.Rules(ctx)
		if err != nil {
			return nil, jobError(err)
		}
		out := &rulesOutput{}
		out.Body.Rules = append([]rules.Rule{}, rs...)
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "save-rule", Method: "PUT", Path: "/api/v1/rules/{id}",
		Summary:     "Create a rule, or replace the one with this id",
		Description: "The expression must compile and give true or false, or the rule is refused. Hosts check their stacks against it at once. Needs the write scope.",
	}, func(ctx context.Context, in *ruleInput) (*struct{}, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		r := rules.Rule{ID: in.ID, Title: in.Body.Title, Scope: in.Body.Scope, Check: in.Body.Check, Message: in.Body.Message, Enabled: in.Body.Enabled}
		if all, err := fl.Rules(ctx); err == nil {
			for _, old := range all {
				if old.ID == r.ID {
					r.Builtin = old.Builtin
				}
			}
		}
		if err := fl.SaveRule(ctx, r); err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "rule.saved", r.ID)
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "check-rule", Method: "POST", Path: "/api/v1/rules/{id}/check",
		Summary: "Say whether a rule would be accepted, saving nothing",
	}, func(ctx context.Context, in *ruleInput) (*checkRuleOutput, error) {
		out := &checkRuleOutput{}
		err := rules.Validate(rules.Rule{ID: in.ID, Title: in.Body.Title, Scope: in.Body.Scope, Check: in.Body.Check, Message: in.Body.Message, Enabled: in.Body.Enabled})
		out.Body.Valid = err == nil
		if err != nil {
			out.Body.Error = err.Error()
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-rule", Method: "DELETE", Path: "/api/v1/rules/{id}",
		Summary:     "Delete a rule, and the waivers that name it",
		Description: "A rule that came with the program can be deleted too, and put back with restore.",
	}, func(ctx context.Context, in *ruleIDInput) (*struct{}, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		if err := fl.RemoveRule(ctx, in.ID); err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "rule.deleted", in.ID)
		return nil, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "restore-rules", Method: "POST", Path: "/api/v1/rules-restore",
		Summary: "Put the rules that came with the program back as they were made", Description: "Rules you made yourself stay.",
	}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		if err := fl.RestoreRules(ctx); err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "rules.restored", "")
		return nil, nil
	})

	huma.Get(api, "/api/v1/waivers", func(ctx context.Context, in *stackQuery) (*waiversOutput, error) {
		views, err := fl.WaiversOf(ctx, in.Host, in.Dir, in.Project)
		if err != nil {
			return nil, jobError(err)
		}
		out := &waiversOutput{}
		out.Body.Waivers = []waiverJSON{}
		for _, v := range views {
			out.Body.Waivers = append(out.Body.Waivers, publicWaiver(v.Waiver, v.Title, v.Status))
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "waive-rule", Method: "POST", Path: "/api/v1/waivers", DefaultStatus: 201,
		Summary: "Say a rule is broken on purpose in a stack, or one of its services",
		Description: "Needs a reason, and may end on a date. Waiving the same rule again for the same stack and service " +
			"changes the reason or the date. The finding moves to the stack's waived list. Needs the write scope.",
	}, func(ctx context.Context, in *waiveInput) (*waiverOutput, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		var expires time.Time
		if in.Body.ExpiresAt != nil {
			expires = *in.Body.ExpiresAt
		}
		w, err := fl.Waive(ctx, fleet.WaiverRequest{
			HostID: in.Body.Host, Project: in.Body.Project, Dir: in.Body.Dir, Rule: in.Body.Rule, Service: in.Body.Service,
			Reason: in.Body.Reason, Expires: expires, Actor: p.Name,
		})
		if err != nil {
			return nil, jobError(err)
		}
		audit(ctx, service, p, "waiver.created", in.Body.Project+" "+w.Rule+" "+w.Service)
		return &waiverOutput{Body: publicWaiver(w, "", "")}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "remove-waiver", Method: "DELETE", Path: "/api/v1/waivers/{id}",
		Summary: "Remove a waiver: the finding counts again", Description: "Needs the write scope.",
	}, func(ctx context.Context, in *waiverIDInput) (*struct{}, error) {
		p, err := writeScope(ctx)
		if err != nil {
			return nil, err
		}
		w, err := fl.Unwaive(ctx, in.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, huma.Error404NotFound("no such waiver")
			}
			return nil, jobError(err)
		}
		audit(ctx, service, p, "waiver.removed", w.Project+" "+w.Rule+" "+w.Service)
		return nil, nil
	})
}
