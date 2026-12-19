package web

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
)

func updatesURL(host, project, dir string) string {
	return "/stack/updates?" + url.Values{"host": {host}, "project": {project}, "dir": {dir}}.Encode()
}

type updatesData struct {
	HostID, Host, Project, Dir string
	Updates                    fleet.Updates
	Review                     fleet.Preview
	// NeedsConfirmation is set when the stack differs from its files or uses
	// variables nothing sets: an update then needs a tick.
	NeedsConfirmation bool
	StackURL          string
	// AnyBatchable is set when a service has a new image to take.
	AnyBatchable bool
}

// short is the start of a digest, enough to tell two apart.
func short(digest string) string {
	digest = strings.TrimPrefix(digest, "sha256:")
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// updatesPage asks the registries and shows what they have.
func (u *ui) updatesPage(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	back := u.stackURL(ref.HostID, ref.Project, ref.Dir)
	host, stack, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
		return
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	ups, err := u.fleet.CheckUpdates(r.Context(), ref)
	if err != nil {
		u.problem(w, r, "Could not check for updates", back, err)
		return
	}
	pv, err := u.fleet.PreviewFile(r.Context(), ref, "")
	if err != nil {
		u.problem(w, r, "Could not check for updates", back, err)
		return
	}
	notice := ""
	if r.FormValue("started") != "" {
		notice = "Checked again."
	}
	u.render(w, r, http.StatusOK, "updates", page{Title: "Updates " + stack.Project, Nav: "stacks", Notice: notice, Data: updatesData{
		HostID: ref.HostID, Host: host.Host.Name, Project: stack.Project, Dir: stack.Dir, Updates: ups, Review: pv,
		NeedsConfirmation: pv.Error == "" && pv.NeedsConfirmation, StackURL: back, AnyBatchable: len(fleet.AvailableStack{Services: ups.Services}.Batchable()) > 0,
	}})
}

// update starts the reviewed update of one service.
func (u *ui) update(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	who, _ := auth.From(r.Context())
	job, err := u.fleet.Update(r.Context(), fleet.JobRequest{
		HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Service: r.PostFormValue("service"), Actor: who.Name,
		Plan: r.PostFormValue("plan"), UseTag: r.PostFormValue("use_tag") == "yes", Confirmed: r.PostFormValue("confirmed") == "yes",
	})
	if err != nil {
		u.problem(w, r, "Could not update", updatesURL(ref.HostID, ref.Project, ref.Dir), err)
		return
	}
	u.auth.Audit(r, who.Name, "job.started", job.HostName+" "+job.Project+" "+job.Action+" "+job.Service)
	http.Redirect(w, r, "/jobs/"+job.ID, http.StatusSeeOther)
}

// rollback starts going back to the image the last update replaced.
func (u *ui) rollback(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	who, _ := auth.From(r.Context())
	job, err := u.fleet.Rollback(r.Context(), fleet.JobRequest{
		HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Service: r.PostFormValue("service"), Actor: who.Name,
	})
	if err != nil {
		u.problem(w, r, "Could not roll back", updatesURL(ref.HostID, ref.Project, ref.Dir), err)
		return
	}
	u.auth.Audit(r, who.Name, "job.started", job.HostName+" "+job.Project+" "+job.Action+" "+job.Service)
	http.Redirect(w, r, "/jobs/"+job.ID, http.StatusSeeOther)
}
