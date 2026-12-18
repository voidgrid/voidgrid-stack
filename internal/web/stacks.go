package web

import (
	"net/http"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

type stacksData struct {
	Query string
	Hosts []fleet.HostStacks
}

type containerRow struct {
	HostID, Host string
	Stack        stacks.Stack
	Service      string
	Container    stacks.Container
}

type containersData struct {
	Query string
	Rows  []containerRow
	Stale []string // hosts whose list is old or missing
}

type stackData struct {
	Host           fleet.HostStacks
	Stack          stacks.Stack
	Actions        []button
	ServiceActions map[string][]button
	Profiles       string
}

func (u *ui) stacks(w http.ResponseWriter, r *http.Request) {
	list, err := u.fleet.Stacks(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	data := stacksData{Query: strings.TrimSpace(r.URL.Query().Get("q")), Hosts: list}
	for i, h := range list {
		var keep []stacks.Stack
		for _, s := range h.Stacks {
			if s.Matches(data.Query) {
				keep = append(keep, s)
			}
		}
		data.Hosts[i].Stacks = keep
	}
	u.render(w, r, http.StatusOK, "stacks", page{Title: "Stacks", Nav: "stacks", Data: data})
}

func (u *ui) containers(w http.ResponseWriter, r *http.Request) {
	list, err := u.fleet.Stacks(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	data := containersData{Query: strings.TrimSpace(r.URL.Query().Get("q"))}
	for _, h := range list {
		if h.Error != "" || !h.Online || h.AsOf.IsZero() {
			data.Stale = append(data.Stale, h.Host.Name)
		}
		for _, s := range h.Stacks {
			for _, svc := range s.Service {
				for _, c := range svc.Containers {
					if s.MatchesContainer(data.Query, svc, c) {
						data.Rows = append(data.Rows, containerRow{HostID: h.Host.ID, Host: h.Host.Name, Stack: s, Service: svc.Name, Container: c})
					}
				}
			}
		}
	}
	u.render(w, r, http.StatusOK, "containers", page{Title: "Containers", Nav: "containers", Data: data})
}

// stack shows one, named by host, project and directory: a project name alone
// can be in two directories.
func (u *ui) stack(w http.ResponseWriter, r *http.Request) {
	list, err := u.fleet.Stacks(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	for _, h := range list {
		for _, s := range h.Stacks {
			if h.Host.ID == q.Get("host") && s.Project == q.Get("project") && s.Dir == q.Get("dir") {
				u.render(w, r, http.StatusOK, "stack", page{Title: s.Project, Nav: "stacks", Data: stackData{
					Host: h, Stack: s, Actions: buttons(h.Host.ID, s), ServiceActions: serviceButtons(h.Host.ID, s), Profiles: strings.Join(s.Profiles, ", "),
				}})
				return
			}
		}
	}
	http.Error(w, "no such stack", http.StatusNotFound)
}
