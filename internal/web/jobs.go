package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/api"
	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// button is one action on a stack or a service, as a form.
type button struct {
	Host, Project, Dir, Service string
	Action                      stacks.Action
	Danger                      bool
}

func (b button) Label() string {
	return strings.ToUpper(string(b.Action[:1])) + string(b.Action[1:])
}

// buttons are the actions that make sense for a stack in this state.
func buttons(host string, s stacks.Stack) []button {
	var actions []stacks.Action
	switch s.State() {
	case stacks.StateDown:
		actions = []stacks.Action{stacks.ActionUp, stacks.ActionPull}
	case stacks.StateRunning:
		actions = []stacks.Action{stacks.ActionRestart, stacks.ActionStop, stacks.ActionPull, stacks.ActionRedeploy, stacks.ActionDown}
	case stacks.StateStopped:
		actions = []stacks.Action{stacks.ActionStart, stacks.ActionUp, stacks.ActionPull, stacks.ActionRedeploy, stacks.ActionDown}
	default:
		actions = []stacks.Action{stacks.ActionUp, stacks.ActionStart, stacks.ActionRestart, stacks.ActionStop, stacks.ActionPull, stacks.ActionRedeploy, stacks.ActionDown}
	}
	var out []button
	for _, a := range actions {
		out = append(out, button{Host: host, Project: s.Project, Dir: s.Dir, Action: a, Danger: a == stacks.ActionDown})
	}
	return out
}

// serviceButtons are the actions for one service, by its name.
func serviceButtons(host string, s stacks.Stack) map[string][]button {
	out := map[string][]button{}
	for _, svc := range s.Service {
		if svc.Orphan || len(svc.Containers) == 0 {
			continue
		}
		running := false
		for _, c := range svc.Containers {
			running = running || c.State == "running"
		}
		actions := []stacks.Action{stacks.ActionStart}
		if running {
			actions = []stacks.Action{stacks.ActionRestart, stacks.ActionStop}
		}
		for _, a := range actions {
			out[svc.Name] = append(out[svc.Name], button{Host: host, Project: s.Project, Dir: s.Dir, Service: svc.Name, Action: a})
		}
	}
	return out
}

type confirmData struct {
	button
	HostName string
	Warning  string
}

// warning says what an action that needs a second look will do, or "" if it
// needs none.
func warning(a stacks.Action, s stacks.Stack) string {
	switch {
	case a == stacks.ActionDown:
		return "This stops and removes the containers and networks of the stack. Volumes are kept."
	case a == stacks.ActionRedeploy:
		return "This recreates every container of the stack, even those whose configuration has not changed."
	case a == stacks.ActionUp && s.State() != stacks.StateDown:
		return "This starts what is missing, and recreates any service whose configuration differs from what is running."
	}
	return ""
}

func (u *ui) stackURL(host, project, dir string) string {
	return "/stack?" + url.Values{"host": {host}, "project": {project}, "dir": {dir}}.Encode()
}

// startJob runs the action asked for by the stack page, after a second look at
// the ones that can disturb what is running.
func (u *ui) startJob(w http.ResponseWriter, r *http.Request) {
	b := button{
		Host: r.PostFormValue("host"), Project: r.PostFormValue("project"), Dir: r.PostFormValue("dir"),
		Service: r.PostFormValue("service"), Action: stacks.Action(r.PostFormValue("action")),
	}
	list, err := u.fleet.Stacks(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	var stack stacks.Stack
	var hostName string
	found := false
	for _, h := range list {
		for _, s := range h.Stacks {
			if h.Host.ID == b.Host && s.Project == b.Project && s.Dir == b.Dir {
				stack, hostName, found = s, h.Host.Name, true
			}
		}
	}
	if !found {
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	if warn := warning(b.Action, stack); warn != "" && b.Service == "" && r.PostFormValue("confirmed") != "yes" {
		u.render(w, r, http.StatusOK, "confirm", page{Title: "Confirm", Nav: "stacks", Data: confirmData{button: b, HostName: hostName, Warning: warn}})
		return
	}
	who, _ := auth.From(r.Context())
	job, err := u.fleet.StartJob(r.Context(), fleet.JobRequest{
		HostID: b.Host, Project: b.Project, Dir: b.Dir, Action: b.Action, Service: b.Service, Actor: who.Name,
	})
	if err != nil {
		status, msg := http.StatusBadGateway, err.Error()
		switch {
		case errors.Is(err, fleet.ErrBusy):
			status = http.StatusConflict
		case errors.Is(err, fleet.ErrInvalid):
			status = http.StatusUnprocessableEntity
		case errors.Is(err, fleet.ErrNoStack), errors.Is(err, fleet.ErrNoHost):
			status = http.StatusNotFound
		case !errors.Is(err, fleet.ErrAgent):
			fail(w, err)
			return
		}
		u.render(w, r, status, "error", page{Title: "Could not start", Nav: "stacks", Error: msg, Data: u.stackURL(b.Host, b.Project, b.Dir)})
		return
	}
	u.auth.Audit(r, who.Name, "job.started", job.HostName+" "+job.Project+" "+job.Action+" "+job.Service)
	http.Redirect(w, r, "/jobs/"+job.ID, http.StatusSeeOther)
}

type jobsData struct{ Jobs []store.Job }

func (u *ui) jobs(w http.ResponseWriter, r *http.Request) {
	list, err := u.db.Jobs(r.Context(), 50)
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, http.StatusOK, "jobs", page{Title: "Jobs", Nav: "jobs", Data: jobsData{Jobs: list}})
}

type jobData struct {
	Job    store.Job
	Output string
	Next   int64
	Back   string
}

func (u *ui) job(w http.ResponseWriter, r *http.Request) {
	j, output, next, err := u.fleet.Output(r.Context(), r.PathValue("id"), 0)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "no such job", http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, http.StatusOK, "job", page{Title: "Job", Nav: "jobs", Data: jobData{Job: j, Output: output, Next: next, Back: u.stackURL(j.HostID, j.Project, j.Dir)}})
}

func (u *ui) setProfiles(w http.ResponseWriter, r *http.Request) {
	var profiles []string
	for _, p := range strings.Split(r.PostFormValue("profiles"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			profiles = append(profiles, p)
		}
	}
	host, project, dir := r.PostFormValue("host"), r.PostFormValue("project"), r.PostFormValue("dir")
	err := api.SetProfiles(r.Context(), u.db, u.fleet, host, dir, project, profiles)
	switch {
	case errors.Is(err, fleet.ErrInvalid):
		u.render(w, r, http.StatusUnprocessableEntity, "error", page{Title: "Profiles", Nav: "stacks", Error: "Profile names use letters, digits, dot, dash and underscore.", Data: u.stackURL(host, project, dir)})
		return
	case errors.Is(err, fleet.ErrNoStack):
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	case err != nil:
		fail(w, err)
		return
	}
	who, _ := auth.From(r.Context())
	u.auth.Audit(r, who.Name, "stack.profiles", project)
	http.Redirect(w, r, u.stackURL(host, project, dir), http.StatusSeeOther)
}
