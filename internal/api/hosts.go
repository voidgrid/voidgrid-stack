package api

import (
	"context"
	"errors"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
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

	huma.Get(api, "/api/v1/hosts", func(ctx context.Context, _ *struct{}) (*hostsOutput, error) {
		list, err := db.Hosts(ctx)
		if err != nil {
			return nil, internal(err)
		}
		out := &hostsOutput{}
		out.Body.Hosts = []host{}
		for _, h := range list {
			out.Body.Hosts = append(out.Body.Hosts, publicHost(h))
		}
		return out, nil
	})

	// Changing which machines the server controls takes a signed-in person.
	huma.Post(api, "/api/v1/registrations/{id}/approve", func(ctx context.Context, in *approveInput) (*hostOutput, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		h, err := agents.Approve(ctx, in.ID, in.Body.Name, in.Body.Address, in.Body.Replace)
		if err != nil {
			return nil, hostError(err)
		}
		audit(ctx, service, p, "host.approved", h.Name)
		return &hostOutput{Body: publicHost(h)}, nil
	})

	huma.Post(api, "/api/v1/registrations/{id}/reject", func(ctx context.Context, in *idInput) (*struct{}, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		if err := db.RejectRegistration(ctx, in.ID); err != nil {
			return nil, hostError(err)
		}
		audit(ctx, service, p, "registration.rejected", in.ID)
		return nil, nil
	})

	huma.Delete(api, "/api/v1/registrations/{id}", func(ctx context.Context, in *idInput) (*struct{}, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		if err := db.ForgetRegistration(ctx, in.ID); err != nil {
			return nil, hostError(err)
		}
		audit(ctx, service, p, "registration.forgotten", in.ID)
		return nil, nil
	})

	huma.Put(api, "/api/v1/hosts/{id}", func(ctx context.Context, in *editHostInput) (*struct{}, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		name, address, err := registry.CheckHost(in.Body.Name, in.Body.Address)
		if err == nil {
			err = db.EditHost(ctx, in.ID, name, address)
		}
		if err != nil {
			return nil, hostError(err)
		}
		audit(ctx, service, p, "host.changed", name+" "+address)
		return nil, nil
	})

	huma.Delete(api, "/api/v1/hosts/{id}", func(ctx context.Context, in *idInput) (*struct{}, error) {
		p, err := person(ctx)
		if err != nil {
			return nil, err
		}
		name, err := db.DeleteHost(ctx, in.ID)
		if err != nil {
			return nil, hostError(err)
		}
		audit(ctx, service, p, "host.removed", name)
		return nil, nil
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

type host struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Address    string     `json:"address"`
	Hostname   string     `json:"hostname"`
	EnrolledAt time.Time  `json:"enrolled_at"`
	LastSeen   *time.Time `json:"last_seen,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	Online     bool       `json:"online"`
	Report     fleet.Info `json:"report"`
}

func publicHost(h store.Host) host {
	out := host{
		ID: h.ID, Name: h.Name, Address: h.Address, Hostname: h.Hostname, EnrolledAt: h.EnrolledAt, LastError: h.LastError,
		Online: fleet.Online(h), Report: fleet.InfoOf(h),
	}
	if !h.LastSeen.IsZero() {
		out.LastSeen = &h.LastSeen
	}
	return out
}

type hostsOutput struct {
	Body struct {
		Hosts []host `json:"hosts"`
	}
}

type hostOutput struct{ Body host }

type idInput struct {
	ID string `path:"id"`
}

type approveInput struct {
	ID   string `path:"id"`
	Body struct {
		Name    string `json:"name,omitempty" maxLength:"64"`
		Address string `json:"address"`
		Replace string `json:"replace,omitempty" doc:"ID of a host this agent is the rebuild of"`
	}
}

type editHostInput struct {
	ID   string `path:"id"`
	Body struct {
		Name    string `json:"name" maxLength:"64"`
		Address string `json:"address"`
	}
}

// hostError maps what enrollment can refuse to a status.
func hostError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("not found, or no longer in that state")
	case errors.Is(err, store.ErrExists):
		return huma.Error409Conflict("that name is taken")
	case errors.Is(err, registry.ErrInput):
		return huma.Error422UnprocessableEntity(err.Error())
	}
	return internal(err)
}
