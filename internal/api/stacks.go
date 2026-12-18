package api

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

type stackItem struct {
	State string `json:"state" doc:"running, partial, idle, stopped or down"`
	stacks.Stack
}

type hostStacks struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	Online bool        `json:"online"`
	AsOf   *time.Time  `json:"as_of,omitempty" doc:"when the stacks were last listed"`
	Error  string      `json:"error,omitempty"`
	Stacks []stackItem `json:"stacks"`
	// RuleErrors are rules the host could not evaluate: they say nothing of
	// its stacks until they are fixed.
	RuleErrors []fleet.RuleError `json:"rule_errors,omitempty"`
}

type stacksOutput struct {
	Body struct {
		Hosts []hostStacks `json:"hosts"`
	}
}

func registerStacks(api huma.API, fl *fleet.Fleet) {
	huma.Get(api, "/api/v1/stacks", func(ctx context.Context, in *struct {
		Q string `query:"q" doc:"match a stack, service, container or image name"`
	},
	) (*stacksOutput, error) {
		list, err := fl.Stacks(ctx)
		if err != nil {
			return nil, internal(err)
		}
		out := &stacksOutput{}
		out.Body.Hosts = []hostStacks{}
		for _, h := range list {
			item := hostStacks{ID: h.Host.ID, Name: h.Host.Name, Online: h.Online, Error: h.Error, Stacks: []stackItem{}, RuleErrors: h.RuleErrors}
			if !h.AsOf.IsZero() {
				item.AsOf = &h.AsOf
			}
			for _, s := range h.Stacks {
				if s.Matches(in.Q) {
					item.Stacks = append(item.Stacks, stackItem{State: s.State(), Stack: s})
				}
			}
			out.Body.Hosts = append(out.Body.Hosts, item)
		}
		return out, nil
	})
}
