package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/enroll"
)

// registration starts the app's registration port and returns a function that
// runs an agent against it until it is approved or d passes.
func (a *app) registration() func(ag *agent.Agent, d time.Duration) error {
	a.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		a.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.agents.Serve(ctx, lis) }()
	a.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			a.t.Error(err)
		}
	})
	text, err := a.agents.JoinToken(ctx)
	if err != nil {
		a.t.Fatal(err)
	}
	token, err := enroll.Parse(text)
	if err != nil {
		a.t.Fatal(err)
	}
	return func(ag *agent.Agent, d time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		return ag.Register(ctx, agent.RegisterConfig{Server: lis.Addr().String(), Token: token, ListenPort: 8802, PollEvery: 20 * time.Millisecond})
	}
}

func (a *app) waitingID() string {
	a.t.Helper()
	list, err := a.db.Registrations(context.Background())
	if err != nil || len(list) != 1 {
		a.t.Fatalf("waiting = %d, %v; want 1", len(list), err)
	}
	return list[0].ID
}

func (a *app) json(method, path, body string) response {
	return a.do(a.client, method, path, strings.NewReader(body), "Content-Type", "application/json")
}

func loadAgent(t *testing.T, dir string) *agent.Agent {
	t.Helper()
	ag, err := agent.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ag
}

func TestApprovalGivesTheAgentItsCertificate(t *testing.T) {
	a := newApp(t)
	a.setup()
	run := a.registration()
	dir := t.TempDir()
	first := loadAgent(t, dir)
	if err := run(first, 500*time.Millisecond); err == nil || first.ID() != "" {
		t.Fatal("enrolled without approval")
	}
	id := a.waitingID()
	if res := a.get("/"); res.status != http.StatusOK || !strings.Contains(res.body, first.Fingerprint()) {
		t.Fatalf("the Hosts page lacks the fingerprint: %d", res.status)
	}
	if res := a.json(http.MethodPost, "/api/v1/registrations/"+id+"/approve", `{"name":"alpha","address":"nope"}`); res.status != http.StatusUnprocessableEntity {
		t.Errorf("bad address = %d", res.status)
	}
	res := a.json(http.MethodPost, "/api/v1/registrations/"+id+"/approve", `{"name":"alpha","address":"10.0.0.1:8802"}`)
	var host struct{ ID string }
	if err := json.Unmarshal([]byte(res.body), &host); err != nil || res.status != http.StatusOK {
		t.Fatalf("approve = %d %s", res.status, res.body)
	}
	if err := run(first, 5*time.Second); err != nil || first.ID() != host.ID {
		t.Fatalf("collect the certificate: %v, id %q", err, first.ID())
	}
	if again := loadAgent(t, dir); again.ID() != host.ID {
		t.Errorf("after a restart the id is %q", again.ID())
	}

	// The host rebuilt: a new agent takes over its ID and name.
	second := loadAgent(t, t.TempDir())
	if err := run(second, 500*time.Millisecond); err == nil {
		t.Fatal("enrolled without approval")
	}
	id2 := a.waitingID()
	if res := a.json(http.MethodPost, "/api/v1/registrations/"+id2+"/approve", `{"name":"alpha","address":"10.0.0.2:8802"}`); res.status != http.StatusConflict {
		t.Errorf("a second host with the same name = %d", res.status)
	}
	if res := a.post("/registrations/"+id2+"/approve", map[string][]string{"address": {"10.0.0.2:8802"}, "replace": {host.ID}}); res.status != http.StatusSeeOther {
		t.Fatalf("replace = %d", res.status)
	}
	if err := run(second, 5*time.Second); err != nil || second.ID() != host.ID {
		t.Fatalf("replacement: %v, id %q", err, second.ID())
	}
	hosts, err := a.db.Hosts(context.Background())
	if err != nil || len(hosts) != 1 || hosts[0].Name != "alpha" || hosts[0].Address != "10.0.0.2:8802" {
		t.Fatalf("hosts = %+v, %v", hosts, err)
	}
	if res := a.json(http.MethodDelete, "/api/v1/hosts/"+host.ID, ""); res.status != http.StatusNoContent {
		t.Errorf("remove = %d", res.status)
	}
}

func TestRejectAndForget(t *testing.T) {
	a := newApp(t)
	a.setup()
	run := a.registration()
	ag := loadAgent(t, t.TempDir())
	if err := run(ag, 500*time.Millisecond); err == nil {
		t.Fatal("enrolled without approval")
	}
	id := a.waitingID()
	if res := a.post("/registrations/"+id+"/reject", nil); res.status != http.StatusSeeOther {
		t.Fatalf("reject = %d", res.status)
	}
	if err := run(ag, 500*time.Millisecond); err == nil || ag.ID() != "" {
		t.Fatal("a rejected agent enrolled")
	}
	if res := a.json(http.MethodPost, "/api/v1/registrations/"+id+"/approve", `{"name":"x","address":"h:1"}`); res.status != http.StatusUnprocessableEntity {
		t.Errorf("approve after reject = %d", res.status)
	}
	if res := a.post("/registrations/"+id+"/forget", nil); res.status != http.StatusSeeOther {
		t.Fatalf("forget = %d", res.status)
	}
	if res := a.post("/registrations/"+id+"/forget", nil); res.status != http.StatusNotFound {
		t.Errorf("forget twice = %d", res.status)
	}
}

func TestAPITokensCannotEnroll(t *testing.T) {
	a := newApp(t)
	a.setup()
	secret, _, err := a.service.NewToken(context.Background(), "all", []string{"read", "write", "exec"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{http.MethodPost, "/api/v1/registrations/x/approve"},
		{http.MethodPost, "/api/v1/registrations/x/reject"},
		{http.MethodDelete, "/api/v1/registrations/x"},
		{http.MethodPut, "/api/v1/hosts/x"},
		{http.MethodDelete, "/api/v1/hosts/x"},
	} {
		res := a.do(newBrowser(t), c[0], c[1], strings.NewReader(`{"name":"n","address":"h:1"}`),
			"Authorization", "Bearer "+secret, "Content-Type", "application/json")
		if res.status != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", c[0], c[1], res.status)
		}
	}
}

func TestActionsNeedTheExecScope(t *testing.T) {
	a := newApp(t)
	a.setup()
	body := `{"host":"nope","project":"p","dir":"/d","action":"up"}`
	post := func(secret string) response {
		return a.do(newBrowser(t), http.MethodPost, "/api/v1/jobs", strings.NewReader(body),
			"Authorization", "Bearer "+secret, "Content-Type", "application/json")
	}
	noExec, _, err := a.service.NewToken(context.Background(), "no-exec", []string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	if res := post(noExec); res.status != http.StatusForbidden {
		t.Errorf("a token without exec = %d, want 403", res.status)
	}
	withExec, _, err := a.service.NewToken(context.Background(), "exec", []string{"read", "write", "exec"})
	if err != nil {
		t.Fatal(err)
	}
	if res := post(withExec); res.status != http.StatusNotFound {
		t.Errorf("a token with exec, for a host that is not there = %d, want 404", res.status)
	}
	put := a.do(newBrowser(t), http.MethodPut, "/api/v1/stack-profiles",
		strings.NewReader(`{"host":"x","project":"p","dir":"/d","profiles":["a"]}`),
		"Authorization", "Bearer "+noExec, "Content-Type", "application/json")
	if put.status != http.StatusForbidden {
		t.Errorf("profiles without exec = %d, want 403", put.status)
	}
	if res := a.post("/jobs", map[string][]string{"host": {"x"}, "project": {"p"}, "dir": {"/d"}, "action": {"up"}}); res.status != http.StatusNotFound {
		t.Errorf("a job for a stack that is not there = %d, want 404", res.status)
	}
	if res := a.get("/api/v1/jobs"); res.status != http.StatusOK || !strings.Contains(res.body, `"jobs":[]`) {
		t.Errorf("jobs = %d %s", res.status, res.body)
	}
}
