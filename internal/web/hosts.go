package web

import (
	"net/http"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type hostsData struct {
	JoinToken     string
	Registrations []store.Registration
}

func (u *ui) hosts(w http.ResponseWriter, r *http.Request) {
	token, err := u.agents.JoinToken(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	list, err := u.db.Registrations(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, http.StatusOK, "hosts", page{Title: "Hosts", Nav: "hosts", Data: hostsData{JoinToken: token, Registrations: list}})
}

func (u *ui) newJoinToken(w http.ResponseWriter, r *http.Request) {
	if err := u.agents.RotateJoinToken(r.Context()); err != nil {
		fail(w, err)
		return
	}
	who, _ := auth.From(r.Context())
	u.auth.Audit(r, who.Name, "join_token.replaced", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
