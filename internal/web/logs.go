package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

func logsURL(host string, s stacks.Stack, service string) string {
	q := url.Values{"host": {host}, "project": {s.Project}, "dir": {s.Dir}}
	if service != "" {
		q.Set("service", service)
	}
	return "/stack/logs?" + q.Encode()
}

func serviceLogs(host string, s stacks.Stack) map[string]string {
	out := map[string]string{}
	for _, svc := range s.Service {
		out[svc.Name] = logsURL(host, s, svc.Name)
	}
	return out
}

type logsData struct {
	HostID, Host string
	Stack        stacks.Stack
	Back         string
	Service      string
	Tail         int
	Since, Until string
	Filter       string
	Follow       bool
	// Previous holds what was kept from before containers were removed.
	Previous []previousRun
}

type previousRun struct {
	fleet.SnapshotInfo
	URL string
}

// logs shows the page that reads a stack's logs. The lines themselves come from
// the API, which static/logs.js calls with the form's values.
func (u *ui) logs(w http.ResponseWriter, r *http.Request) {
	h, s, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
		return
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	tail, err := strconv.Atoi(q.Get("tail"))
	if err != nil || tail < 0 || tail > stacks.MaxTail {
		tail = 200
	}
	running, _ := s.Running()
	var previous []previousRun
	if list, err := u.fleet.Snapshots(r.Context(), fleet.FileRef{HostID: h.Host.ID, Project: s.Project, Dir: s.Dir}); err == nil {
		for _, sn := range list {
			previous = append(previous, previousRun{SnapshotInfo: sn, URL: snapshotURL(h.Host.ID, s.Project, s.Dir, sn.ID)})
		}
	}
	u.render(w, r, http.StatusOK, "logs", page{Title: "Logs " + s.Project, Nav: "stacks", Data: logsData{
		HostID: h.Host.ID, Host: h.Host.Name, Stack: s, Back: "/stack?" + stackQuery(h.Host.ID, s),
		Service: q.Get("service"), Tail: tail, Since: strings.TrimSpace(q.Get("since")), Until: strings.TrimSpace(q.Get("until")),
		Filter: q.Get("filter"), Follow: running > 0 && q.Get("until") == "" && q.Get("follow") != "0", Previous: previous,
	}})
}

func stackQuery(host string, s stacks.Stack) string {
	return url.Values{"host": {host}, "project": {s.Project}, "dir": {s.Dir}}.Encode()
}

func snapshotURL(host, project, dir, id string) string {
	return "/stack/logs/snapshot?" + url.Values{"host": {host}, "project": {project}, "dir": {dir}, "id": {id}}.Encode()
}

type snapshotData struct {
	HostID, Host, Project, Dir string
	Info                       fleet.SnapshotInfo
	Text                       string
	Filter                     string
	Tail                       int
	LogsURL, DownloadURL       string
}

// snapshot shows logs kept from before a container was removed.
func (u *ui) snapshot(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	logs := "/stack/logs?" + url.Values{"host": {ref.HostID}, "project": {ref.Project}, "dir": {ref.Dir}}.Encode()
	host, stack, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
		return
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	id, filter := r.FormValue("id"), strings.TrimSpace(r.FormValue("filter"))
	tail, err := strconv.Atoi(r.FormValue("tail"))
	if err != nil || tail < 0 || tail > stacks.MaxTail {
		tail = 0
	}
	info, text, err := u.fleet.Snapshot(r.Context(), ref, id, filter, tail)
	if err != nil {
		u.problem(w, r, "Could not read the kept logs", logs, err)
		return
	}
	download := "/api/v1/log-snapshot?" + url.Values{"host": {ref.HostID}, "project": {ref.Project}, "dir": {ref.Dir}, "id": {id}, "download": {"true"}}.Encode()
	u.render(w, r, http.StatusOK, "snapshot", page{Title: "Kept logs " + stack.Project, Nav: "stacks", Data: snapshotData{
		HostID: ref.HostID, Host: host.Host.Name, Project: stack.Project, Dir: stack.Dir, Info: info, Text: text, Filter: filter, Tail: tail,
		LogsURL: logs, DownloadURL: download,
	}})
}
