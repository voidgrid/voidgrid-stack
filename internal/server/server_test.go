package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/api"
	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/config"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type app struct {
	t       *testing.T
	db      *store.Store
	service *auth.Service
	agents  *registry.Registry
	url     string
	client  *http.Client // keeps cookies, does not follow redirects
}

func newApp(t *testing.T) *app {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	service := auth.New(db)
	cert, err := pki.LoadOrCreateRegistryCert(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadOrCreateCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agents := registry.New(db, cert, ca)
	hosts := fleet.New(context.Background(), db, ca, tls.Certificate{})
	srv := httptest.NewServer(handler(service, db, agents, hosts))
	t.Cleanup(srv.Close)
	return &app{t: t, db: db, service: service, agents: agents, url: srv.URL, client: newBrowser(t)}
}

func newBrowser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type response struct {
	status   int
	location string
	body     string
}

func (a *app) do(client *http.Client, method, path string, body io.Reader, headers ...string) response {
	a.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, a.url+path, body)
	if err != nil {
		a.t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	text, err := io.ReadAll(res.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := res.Body.Close(); err != nil {
		a.t.Fatal(err)
	}
	return response{res.StatusCode, res.Header.Get("Location"), string(text)}
}

func (a *app) get(path string) response { return a.do(a.client, http.MethodGet, path, nil) }

func (a *app) post(path string, form url.Values) response {
	return a.do(a.client, http.MethodPost, path, strings.NewReader(form.Encode()), "Content-Type", "application/x-www-form-urlencoded")
}

var codePattern = regexp.MustCompile(`[a-z2-7]{4}(-[a-z2-7]{4}){3}`)

// setup runs the wizard and returns the recovery codes; the client is then
// signed in.
func (a *app) setup() []string {
	a.t.Helper()
	token, err := a.service.SetupToken(context.Background())
	if err != nil {
		a.t.Fatal(err)
	}
	res := a.post("/setup", url.Values{"token": {token}})
	codes := codePattern.FindAllString(res.body, -1)
	if res.status != http.StatusOK || len(codes) != 10 {
		a.t.Fatalf("setup = %d with %d codes", res.status, len(codes))
	}
	return codes
}

var closedPages = []string{"/", "/stacks", "/stack", "/containers", "/jobs", "/jobs/x", "/tokens", "/audit", "/settings", "/nope", "/api", "/static"}

var closedAPI = []string{"/api/v1/stacks", "/api/v1/jobs", "/api/v1/jobs/x", "/api/v1/me", "/api/v1/tokens", "/api/v1/audit", "/api/v1/openapi.json", "/api/v1/schemas/meOutputBody.json", "/api/nope"}

func TestEverythingIsClosedUntilSignedIn(t *testing.T) {
	a := newApp(t)
	check := func(stage, pageTarget string) {
		for _, path := range closedPages {
			if res := a.do(newBrowser(t), http.MethodGet, path, nil); res.status == http.StatusOK ||
				(res.status == http.StatusSeeOther && res.location != pageTarget) {
				t.Errorf("%s: GET %s = %d %q", stage, path, res.status, res.location)
			}
		}
		for _, path := range closedAPI {
			if res := a.do(newBrowser(t), http.MethodGet, path, nil); res.status != http.StatusUnauthorized {
				t.Errorf("%s: GET %s = %d, want 401", stage, path, res.status)
			}
		}
		for _, path := range []string{"/tokens", "/settings/oidc", "/settings/recovery-codes", "/tokens/1/revoke", "/api/v1/tokens"} {
			res := a.do(newBrowser(t), http.MethodPost, path, nil)
			if res.status != http.StatusSeeOther && res.status != http.StatusUnauthorized {
				t.Errorf("%s: POST %s = %d", stage, path, res.status)
			}
		}
		if res := a.get("/healthz"); res.status != http.StatusOK {
			t.Errorf("%s: healthz = %d", stage, res.status)
		}
	}
	check("before setup", "/setup")
	a.setup()
	check("after setup", "/auth/login")

	// Every operation in the API's own description is closed too.
	spec := api.Register(http.NewServeMux(), a.service, a.db, a.agents, nil).OpenAPI()
	for path := range spec.Paths {
		if res := a.do(newBrowser(t), http.MethodGet, strings.ReplaceAll(path, "{id}", "1"), nil); res.status != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", path, res.status)
		}
	}
}

func TestSetupAndRecoveryCodes(t *testing.T) {
	a := newApp(t)
	if res := a.post("/setup", url.Values{"token": {"wrong"}}); res.status != http.StatusForbidden {
		t.Fatalf("wrong setup token = %d", res.status)
	}
	codes := a.setup()
	if res := a.get("/"); res.status != http.StatusOK || !strings.Contains(res.body, "Sign out") {
		t.Fatalf("signed in after setup: %d", res.status)
	}
	// Setup works once, even with the token it was given.
	if res := a.post("/setup", url.Values{"token": {""}}); res.status == http.StatusOK {
		t.Error("setup ran twice")
	}

	other := newBrowser(t)
	signIn := func(code string) int {
		return a.do(other, http.MethodPost, "/auth/recovery", strings.NewReader(url.Values{"code": {code}}.Encode()),
			"Content-Type", "application/x-www-form-urlencoded").status
	}
	if got := signIn(strings.ToUpper(codes[0])); got != http.StatusSeeOther {
		t.Fatalf("recovery code = %d", got)
	}
	if got := signIn(codes[0]); got != http.StatusForbidden {
		t.Errorf("reused code = %d, want 403", got)
	}

	// New codes end the other session and the old codes, but not this session.
	res := a.post("/settings/recovery-codes", nil)
	if res.status != http.StatusOK || len(codePattern.FindAllString(res.body, -1)) != 10 {
		t.Fatalf("new codes = %d", res.status)
	}
	if got := a.do(other, http.MethodGet, "/", nil).status; got != http.StatusSeeOther {
		t.Errorf("other session after new codes = %d, want signed out", got)
	}
	if got := signIn(codes[1]); got != http.StatusForbidden {
		t.Errorf("old code = %d, want 403", got)
	}
	if got := a.get("/").status; got != http.StatusOK {
		t.Errorf("own session = %d", got)
	}

	// Signing out ends the session on the server, not just in the browser.
	u, err := url.Parse(a.url)
	if err != nil {
		t.Fatal(err)
	}
	stolen := a.client.Jar.Cookies(u)
	a.post("/auth/logout", nil)
	copied := newBrowser(t)
	copied.Jar.SetCookies(u, stolen)
	if got := a.do(copied, http.MethodGet, "/", nil).status; got != http.StatusSeeOther {
		t.Errorf("copied cookie after sign-out = %d", got)
	}
}

func TestRecover(t *testing.T) {
	a := newApp(t)
	old := a.setup()
	token, err := a.service.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := a.get("/"); got.location != "/setup" {
		t.Errorf("after recover: %d %q, want setup", got.status, got.location)
	}
	res := a.post("/setup", url.Values{"token": {token}})
	if res.status != http.StatusOK || strings.Contains(res.body, old[0]) {
		t.Errorf("setup after recover = %d", res.status)
	}
}

func TestCrossSitePostIsRefused(t *testing.T) {
	a := newApp(t)
	a.setup()
	res := a.do(a.client, http.MethodPost, "/settings/recovery-codes", nil, "Sec-Fetch-Site", "cross-site")
	if res.status != http.StatusForbidden {
		t.Errorf("cross-site post = %d, want 403", res.status)
	}
}

func TestAPITokens(t *testing.T) {
	a := newApp(t)
	a.setup()
	create := func(name, scopes string) string {
		res := a.do(a.client, http.MethodPost, "/api/v1/tokens",
			strings.NewReader(`{"name":"`+name+`","scopes":[`+scopes+`]}`), "Content-Type", "application/json")
		var out struct{ Secret string }
		if err := json.Unmarshal([]byte(res.body), &out); err != nil || !strings.HasPrefix(out.Secret, "vgst_") {
			t.Fatalf("create %s = %d %s", name, res.status, res.body)
		}
		return "Bearer " + out.Secret
	}
	reader := create("reader", `"read"`)
	writer := create("writer", `"read","write"`)

	script := newBrowser(t) // no cookie
	for _, c := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"read", http.MethodGet, "/api/v1/me", reader, http.StatusOK},
		{"read token writing", http.MethodPost, "/api/v1/tokens", reader, http.StatusForbidden},
		{"token making a token", http.MethodPost, "/api/v1/tokens", writer, http.StatusForbidden},
		{"token revoking", http.MethodDelete, "/api/v1/tokens/1", writer, http.StatusForbidden},
		{"token on a page", http.MethodGet, "/settings", writer, http.StatusForbidden},
		{"wrong token", http.MethodGet, "/api/v1/me", "Bearer vgst_nope", http.StatusUnauthorized},
	} {
		body := strings.NewReader(`{"name":"x","scopes":["exec"]}`)
		if res := a.do(script, c.method, c.path, body, "Authorization", c.token, "Content-Type", "application/json"); res.status != c.want {
			t.Errorf("%s = %d %s, want %d", c.name, res.status, res.body, c.want)
		}
	}

	// A revoked token stops working, and secrets are never listed.
	if res := a.get("/api/v1/tokens"); strings.Contains(res.body, "vgst_") {
		t.Error("the list shows a secret")
	}
	if res := a.do(a.client, http.MethodDelete, "/api/v1/tokens/1", nil); res.status != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", res.status, res.body)
	}
	if res := a.do(script, http.MethodGet, "/api/v1/me", nil, "Authorization", reader); res.status != http.StatusUnauthorized {
		t.Errorf("revoked token = %d", res.status)
	}
	res := a.get("/api/v1/audit")
	for _, action := range []string{"setup.completed", "token.created", "token.revoked"} {
		if !strings.Contains(res.body, action) {
			t.Errorf("audit lacks %s", action)
		}
	}
	for _, path := range []string{"/audit", "/tokens", "/settings"} {
		if res := a.get(path); res.status != http.StatusOK {
			t.Errorf("GET %s = %d", path, res.status)
		}
	}
}

func TestServeStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, http.NotFoundHandler()) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestRunFailsWithoutADataDirectory(t *testing.T) {
	err := Run(context.Background(), config.Server{ListenAddr: "127.0.0.1:0", RegisterAddr: "127.0.0.1:0", DataDir: "/dev/null/nope"})
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestJoinTokenIsForPeopleOnly(t *testing.T) {
	a := newApp(t)
	a.setup()
	home := a.get("/")
	token, err := a.agents.JoinToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(home.body, token) {
		t.Error("the Hosts page does not show the join token")
	}
	if res := a.get("/api/v1/join-token"); res.status != http.StatusOK || !strings.Contains(res.body, token) {
		t.Errorf("join token for a session = %d", res.status)
	}
	secret, _, err := a.service.NewToken(context.Background(), "all", auth.Scopes)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		res := a.do(newBrowser(t), method, "/api/v1/join-token", nil, "Authorization", "Bearer "+secret)
		if res.status != http.StatusForbidden || strings.Contains(res.body, token) {
			t.Errorf("%s join token with an API token = %d", method, res.status)
		}
	}
	if res := a.post("/hosts/join-token", nil); res.status != http.StatusSeeOther {
		t.Errorf("new join token = %d", res.status)
	}
	if strings.Contains(a.get("/").body, token) {
		t.Error("the old token is still shown")
	}
	if res := a.get("/api/v1/registrations"); res.status != http.StatusOK || !strings.Contains(res.body, `"registrations":[]`) {
		t.Errorf("registrations = %d %s", res.status, res.body)
	}
}
