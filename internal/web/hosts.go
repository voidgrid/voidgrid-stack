package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type hostRow struct {
	store.Host
	Online bool
	Info   fleet.Info
}

type hostsData struct {
	Hosts         []hostRow
	JoinToken     string
	Registrations []store.Registration
}

func (u *ui) hostsData(ctx context.Context) (data hostsData, err error) {
	hosts, err := u.db.Hosts(ctx)
	if err != nil {
		return data, err
	}
	for _, h := range hosts {
		data.Hosts = append(data.Hosts, hostRow{Host: h, Online: fleet.Online(h), Info: fleet.InfoOf(h)})
	}
	if data.Registrations, err = u.db.Registrations(ctx); err != nil {
		return data, err
	}
	data.JoinToken, err = u.agents.JoinToken(ctx)
	return data, err
}

func (u *ui) showHosts(w http.ResponseWriter, r *http.Request, status int, message string) {
	data, err := u.hostsData(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, status, "hosts", page{Title: "Hosts", Nav: "hosts", Error: message, Data: data})
}

func (u *ui) hosts(w http.ResponseWriter, r *http.Request) { u.showHosts(w, r, http.StatusOK, "") }

// done finishes a change to the hosts: an audit line and back to the page, or
// the page with what was wrong.
func (u *ui) done(w http.ResponseWriter, r *http.Request, err error, action, detail string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		u.showHosts(w, r, http.StatusNotFound, "Not found, or no longer in that state.")
	case errors.Is(err, store.ErrExists):
		u.showHosts(w, r, http.StatusConflict, "That name is taken.")
	case errors.Is(err, registry.ErrInput):
		u.showHosts(w, r, http.StatusBadRequest, err.Error())
	case err != nil:
		fail(w, err)
	default:
		who, _ := auth.From(r.Context())
		u.auth.Audit(r, who.Name, action, detail)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func (u *ui) approve(w http.ResponseWriter, r *http.Request) {
	h, err := u.agents.Approve(r.Context(), r.PathValue("id"),
		r.PostFormValue("name"), r.PostFormValue("address"), r.PostFormValue("replace"))
	u.done(w, r, err, "host.approved", h.Name)
}

func (u *ui) reject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	u.done(w, r, u.db.RejectRegistration(r.Context(), id), "registration.rejected", id)
}

func (u *ui) forget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	u.done(w, r, u.db.ForgetRegistration(r.Context(), id), "registration.forgotten", id)
}

func (u *ui) editHost(w http.ResponseWriter, r *http.Request) {
	name, address, err := registry.CheckHost(r.PostFormValue("name"), r.PostFormValue("address"))
	if err == nil {
		err = u.db.EditHost(r.Context(), r.PathValue("id"), name, address)
	}
	u.done(w, r, err, "host.changed", name+" "+address)
}

func (u *ui) removeHost(w http.ResponseWriter, r *http.Request) {
	name, err := u.db.DeleteHost(r.Context(), r.PathValue("id"))
	u.done(w, r, err, "host.removed", name)
}

func (u *ui) newJoinToken(w http.ResponseWriter, r *http.Request) {
	u.done(w, r, u.agents.RotateJoinToken(r.Context()), "join_token.replaced", "")
}
