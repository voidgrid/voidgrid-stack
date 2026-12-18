package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
	u.render(w, r, http.StatusOK, "logs", page{Title: "Logs " + s.Project, Nav: "stacks", Data: logsData{
		HostID: h.Host.ID, Host: h.Host.Name, Stack: s, Back: "/stack?" + stackQuery(h.Host.ID, s),
		Service: q.Get("service"), Tail: tail, Since: strings.TrimSpace(q.Get("since")), Until: strings.TrimSpace(q.Get("until")),
		Filter: q.Get("filter"), Follow: running > 0 && q.Get("until") == "" && q.Get("follow") != "0",
	}})
}

func stackQuery(host string, s stacks.Stack) string {
	return url.Values{"host": {host}, "project": {s.Project}, "dir": {s.Dir}}.Encode()
}
