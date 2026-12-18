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
	LogsURL        string
	UpdatesURL     string
	ServiceLogs    map[string]string
	Files          stackFilesData
	// Waivers holds those that no longer cover anything: expired, or nothing
	// they cover is found now. The active ones are with the waived findings.
	Waivers []fleet.WaiverView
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

// find returns the stack named by host, project and directory in the query: a
// project name alone can be in two directories.
func (u *ui) find(r *http.Request) (fleet.HostStacks, stacks.Stack, bool, error) {
	list, err := u.fleet.Stacks(r.Context())
	if err != nil {
		return fleet.HostStacks{}, stacks.Stack{}, false, err
	}
	for _, h := range list {
		for _, s := range h.Stacks {
			if h.Host.ID == r.FormValue("host") && s.Project == r.FormValue("project") && s.Dir == r.FormValue("dir") {
				return h, s, true, nil
			}
		}
	}
	return fleet.HostStacks{}, stacks.Stack{}, false, nil
}

// stack shows one.
func (u *ui) stack(w http.ResponseWriter, r *http.Request) {
	h, s, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
	default:
		var files stackFilesData
		if h.Online {
			files = u.filesFor(r, h.Host.ID, s)
		}
		var idle []fleet.WaiverView
		if views, err := u.fleet.WaiversOf(r.Context(), h.Host.ID, s.Dir, s.Project); err == nil {
			for _, v := range views {
				if v.Status != fleet.WaiverActive {
					idle = append(idle, v)
				}
			}
		}
		u.render(w, r, http.StatusOK, "stack", page{Title: s.Project, Nav: "stacks", Data: stackData{
			Host: h, Stack: s, Actions: buttons(h.Host.ID, s), ServiceActions: serviceButtons(h.Host.ID, s), Profiles: strings.Join(s.Profiles, ", "),
			LogsURL: logsURL(h.Host.ID, s, ""), UpdatesURL: updatesURL(h.Host.ID, s.Project, s.Dir), ServiceLogs: serviceLogs(h.Host.ID, s),
			Files: files, Waivers: idle,
		}})
	}
}
