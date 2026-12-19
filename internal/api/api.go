// Package api is the JSON API, described by OpenAPI at /api/v1/openapi.json.
// The server has already identified the caller and checked the read or write
// scope before a request gets here.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
	"github.com/voidgrid/voidgrid-stack/internal/version"
)

type requestKey struct{}

type token struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func publicToken(t store.Token) token {
	out := token{ID: t.ID, Name: t.Name, Scopes: t.Scopes, CreatedAt: t.CreatedAt}
	if !t.LastUsedAt.IsZero() {
		out.LastUsedAt = &t.LastUsedAt
	}
	return out
}

type event struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail"`
	Source string    `json:"source"`
}

type meOutput struct {
	Body struct {
		Name   string   `json:"name"`
		Via    string   `json:"via"`
		Scopes []string `json:"scopes"`
	}
}

type tokensOutput struct {
	Body struct {
		Tokens []token `json:"tokens"`
	}
}

type newTokenInput struct {
	Body struct {
		Name   string   `json:"name" minLength:"1" maxLength:"64"`
		Scopes []string `json:"scopes" minItems:"1" enum:"read,write,exec"`
	}
}

type newTokenOutput struct {
	Body struct {
		Token  token  `json:"token"`
		Secret string `json:"secret" doc:"Shown only here; it cannot be read again"`
	}
}

type auditInput struct {
	Limit int `query:"limit" default:"100" minimum:"1" maximum:"1000"`
}

type auditOutput struct {
	Body struct {
		Events []event `json:"events"`
	}
}

// Register adds the API to mux.
func Register(mux *http.ServeMux, service *auth.Service, db *store.Store, agents *registry.Registry, fl *fleet.Fleet) huma.API {
	config := huma.DefaultConfig("voidgrid-stack", version.Version)
	config.OpenAPIPath = "/api/v1/openapi"
	config.SchemasPath = "/api/v1/schemas"
	config.DocsPath = "" // the bundled docs page loads scripts from the internet
	api := humago.New(mux, config)
	// Handlers that audit need the request for the caller's address.
	api.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		r, _ := humago.Unwrap(ctx)
		next(huma.WithValue(ctx, requestKey{}, r))
	})

	huma.Get(api, "/api/v1/me", func(ctx context.Context, _ *struct{}) (*meOutput, error) {
		p, _ := auth.From(ctx)
		out := &meOutput{}
		out.Body.Name, out.Body.Via, out.Body.Scopes = p.Name, p.Via, p.Scopes
		return out, nil
	})

	huma.Get(api, "/api/v1/tokens", func(ctx context.Context, _ *struct{}) (*tokensOutput, error) {
		tokens, err := db.Tokens(ctx)
		if err != nil {
			return nil, internal(err)
		}
		out := &tokensOutput{}
		out.Body.Tokens = []token{}
		for _, t := range tokens {
			out.Body.Tokens = append(out.Body.Tokens, publicToken(t))
		}
		return out, nil
	})

	huma.Post(api, "/api/v1/tokens", func(ctx context.Context, in *newTokenInput) (*newTokenOutput, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		secret, created, err := service.NewToken(ctx, in.Body.Name, in.Body.Scopes)
		if errors.Is(err, store.ErrExists) {
			return nil, huma.Error409Conflict(err.Error())
		}
		if err != nil {
			return nil, huma.Error422UnprocessableEntity(err.Error())
		}
		audit(ctx, service, p, "token.created", created.Name)
		out := &newTokenOutput{}
		out.Body.Token, out.Body.Secret = publicToken(created), secret
		return out, nil
	})

	huma.Delete(api, "/api/v1/tokens/{id}", func(ctx context.Context, in *struct {
		ID int64 `path:"id"`
	},
	) (*struct{}, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		name, err := db.DeleteToken(ctx, in.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, huma.Error404NotFound("no such token")
		}
		if err != nil {
			return nil, internal(err)
		}
		audit(ctx, service, p, "token.revoked", name)
		return nil, nil
	})

	registerHosts(api, service, db, agents)
	registerStacks(api, fl)
	registerJobs(api, service, db, fl)
	registerLogs(api, fl)
	registerFiles(api, service, fl)
	registerUpdates(api, service, fl, db)
	registerSnapshots(api, fl)
	registerRules(api, service, fl)

	huma.Get(api, "/api/v1/audit", func(ctx context.Context, in *auditInput) (*auditOutput, error) {
		events, err := db.Events(ctx, in.Limit)
		if err != nil {
			return nil, internal(err)
		}
		out := &auditOutput{}
		out.Body.Events = []event{}
		for _, e := range events {
			out.Body.Events = append(out.Body.Events, event(e))
		}
		return out, nil
	})
	return api
}

// person refuses API tokens. A token must not make another with more scopes than
// it has, or read the join token.
func person(ctx context.Context) (auth.Principal, error) {
	p, ok := auth.From(ctx)
	if !ok || !p.IsSession() {
		return p, huma.Error403Forbidden("sign in for this; an API token cannot do it")
	}
	return p, nil
}

func audit(ctx context.Context, service *auth.Service, p auth.Principal, action, detail string) {
	if r, ok := ctx.Value(requestKey{}).(*http.Request); ok {
		service.Audit(r, p.Name, action, detail)
	}
}

func internal(err error) error {
	slog.Error("api", "err", err)
	return huma.Error500InternalServerError("internal error")
}
