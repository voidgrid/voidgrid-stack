package web

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/voidgrid/voidgrid-stack/internal/api"
	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type availableData struct {
	Stacks  []availableRow
	Running *fleet.Batch
	Recent  []fleet.Batch
}

type availableRow struct {
	fleet.AvailableStack
	Value     string // what the checkbox sends
	Batchable []fleet.UpdateInfo
	Later     []fleet.UpdateInfo // a later tag only: for a person to review
	URL       string
}

func stackValue(host, project, dir string) string {
	return url.Values{"host": {host}, "project": {project}, "dir": {dir}}.Encode()
}

// availablePage lists the stacks with updates, from the last checks.
func (u *ui) availablePage(w http.ResponseWriter, r *http.Request) {
	list, err := u.fleet.Available(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	data := availableData{}
	for _, a := range list {
		row := availableRow{AvailableStack: a, Value: stackValue(a.HostID, a.Project, a.Dir), Batchable: a.Batchable(), URL: updatesURL(a.HostID, a.Project, a.Dir)}
		for _, s := range a.Services {
			if (!s.CanUpdate() || s.Plan == "") && s.NewTag != "" {
				row.Later = append(row.Later, s)
			}
		}
		data.Stacks = append(data.Stacks, row)
	}
	batches := u.fleet.Batches()
	for i := range batches {
		if batches[i].Status == fleet.BatchRunning {
			data.Running = &batches[i]
			continue
		}
		if len(data.Recent) < 5 {
			data.Recent = append(data.Recent, batches[i])
		}
	}
	notice := ""
	if r.FormValue("empty") != "" {
		notice = "Choose at least one stack."
	}
	u.render(w, r, http.StatusOK, "available", page{Title: "Updates", Nav: "updates", Notice: notice, Data: data})
}

// startBatch updates the chosen stacks.
func (u *ui) startBatch(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var refs []fleet.FileRef
	for _, v := range r.PostForm["stack"] {
		q, err := url.ParseQuery(v)
		if err != nil {
			http.Error(w, "bad stack", http.StatusBadRequest)
			return
		}
		refs = append(refs, fleet.FileRef{HostID: q.Get("host"), Project: q.Get("project"), Dir: q.Get("dir")})
	}
	if len(refs) == 0 {
		http.Redirect(w, r, "/updates?empty=1", http.StatusSeeOther)
		return
	}
	who, _ := auth.From(r.Context())
	b, err := u.fleet.StartBatch(r.Context(), who.Name, refs, func(j store.Job) {
		u.auth.Audit(r, who.Name, "job.started", j.HostName+" "+j.Project+" "+j.Action+" "+j.Service)
	})
	if err != nil {
		u.problem(w, r, "Could not start the batch", "/updates", err)
		return
	}
	u.auth.Audit(r, who.Name, "batch.started", b.ID)
	http.Redirect(w, r, "/updates/batch?id="+url.QueryEscape(b.ID), http.StatusSeeOther)
}

type batchData struct {
	Batch   fleet.Batch
	Running bool
}

// batchPage shows how a batch is going; it reloads itself while it runs.
func (u *ui) batchPage(w http.ResponseWriter, r *http.Request) {
	b, ok := u.fleet.BatchByID(r.FormValue("id"))
	if !ok {
		http.Error(w, "no such batch: batches are kept until the server restarts", http.StatusNotFound)
		return
	}
	u.render(w, r, http.StatusOK, "batch", page{Title: "Batch of updates", Nav: "updates", Data: batchData{Batch: b, Running: b.Status == fleet.BatchRunning}})
}

// setIngress marks a stack as ingress, or not.
func (u *ui) setIngress(w http.ResponseWriter, r *http.Request) {
	host, project, dir := r.PostFormValue("host"), r.PostFormValue("project"), r.PostFormValue("dir")
	on := r.PostFormValue("ingress") == "yes"
	err := api.SetIngress(r.Context(), u.db, u.fleet, host, dir, project, on)
	switch {
	case errors.Is(err, fleet.ErrNoStack):
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	case err != nil:
		fail(w, err)
		return
	}
	who, _ := auth.From(r.Context())
	u.auth.Audit(r, who.Name, "stack.ingress", project)
	http.Redirect(w, r, u.stackURL(host, project, dir), http.StatusSeeOther)
}
