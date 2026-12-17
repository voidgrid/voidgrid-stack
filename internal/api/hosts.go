package api

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type registration struct {
	ID          string    `json:"id"`
	Hostname    string    `json:"hostname"`
	Address     string    `json:"address"`
	Version     string    `json:"version"`
	Fingerprint string    `json:"fingerprint"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	LastSeen    time.Time `json:"last_seen"`
}

type registrationsOutput struct {
	Body struct {
		Registrations []registration `json:"registrations"`
	}
}

type joinTokenOutput struct {
	Body struct {
		Token string `json:"token"`
	}
}

func registerHosts(api huma.API, service *auth.Service, db *store.Store, agents *registry.Registry) {
	huma.Get(api, "/api/v1/registrations", func(ctx context.Context, _ *struct{}) (*registrationsOutput, error) {
		list, err := db.Registrations(ctx)
		if err != nil {
			return nil, internal(err)
		}
		out := &registrationsOutput{}
		out.Body.Registrations = []registration{}
		for _, r := range list {
			out.Body.Registrations = append(out.Body.Registrations, registration{
				ID: r.ID, Hostname: r.Hostname, Address: r.Address, Version: r.Version,
				Fingerprint: r.Fingerprint, Status: r.Status, CreatedAt: r.CreatedAt, LastSeen: r.LastSeen,
			})
		}
		return out, nil
	})

	current := func(ctx context.Context) (*joinTokenOutput, error) {
		token, err := agents.JoinToken(ctx)
		if err != nil {
			return nil, internal(err)
		}
		out := &joinTokenOutput{}
		out.Body.Token = token
		return out, nil
	}
	huma.Get(api, "/api/v1/join-token", func(ctx context.Context, _ *struct{}) (*joinTokenOutput, error) {
		if _, err := person(ctx); err != nil {
			return nil, err
		}
		return current(ctx)
	})
	huma.Post(api, "/api/v1/join-token", func(ctx context.Context, _ *struct{}) (*joinTokenOutput, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		if err := agents.RotateJoinToken(ctx); err != nil {
			return nil, internal(err)
		}
		audit(ctx, service, p, "join_token.replaced", "")
		return current(ctx)
	})
}
