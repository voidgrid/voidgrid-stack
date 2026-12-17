package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
)

// fakeProvider is just enough of an OIDC provider. claims is what the next ID
// token says about the user; nonce comes from the sign-in that asked.
type fakeProvider struct {
	url    string
	claims map[string]any
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Error(err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{
			"issuer": p.url, "authorization_endpoint": p.url + "/authorize", "token_endpoint": p.url + "/token",
			"jwks_uri": p.url + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		claims := map[string]any{"iss": p.url, "aud": "stack", "sub": "1", "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}
		id, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Error(err)
		}
		reply(w, map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": id})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func TestOIDCSignIn(t *testing.T) {
	a := newApp(t)
	a.setup()
	provider := newFakeProvider(t)
	form := url.Values{
		"enabled": {"on"}, "issuer": {provider.url}, "client_id": {"stack"}, "client_secret": {"very-secret"},
		"redirect_url": {a.url + "/auth/callback"}, "allowed_emails": {""},
	}
	if res := a.post("/settings/oidc", form); res.status != http.StatusBadRequest || !strings.Contains(res.body, "allowed email") {
		t.Fatalf("no allowed email = %d", res.status)
	}
	form.Set("allowed_emails", "me@example.com")
	if res := a.post("/settings/oidc", form); res.status != http.StatusOK || strings.Contains(res.body, "very-secret") {
		t.Fatalf("save = %d, or the secret came back", res.status)
	}

	// signIn goes through the flow and returns the browser and the last status.
	signIn := func(claims map[string]any, breakState bool) (*http.Client, int) {
		browser := newBrowser(t)
		start := a.do(browser, http.MethodGet, "/auth/start", nil)
		to, err := url.Parse(start.location)
		if err != nil || start.status != http.StatusSeeOther {
			t.Fatalf("start = %d %q", start.status, start.location)
		}
		q := to.Query()
		if q.Get("code_challenge_method") != "S256" {
			t.Error("no PKCE")
		}
		provider.claims = map[string]any{"nonce": q.Get("nonce")}
		for k, v := range claims {
			provider.claims[k] = v
		}
		state := q.Get("state")
		if breakState {
			state = "other"
		}
		return browser, a.do(browser, http.MethodGet, "/auth/callback?code=c&state="+url.QueryEscape(state), nil).status
	}

	for name, c := range map[string]struct {
		claims     map[string]any
		breakState bool
	}{
		"address not allowed": {claims: map[string]any{"email": "you@example.com"}},
		"unverified address":  {claims: map[string]any{"email": "me@example.com", "email_verified": false}},
		"wrong nonce":         {claims: map[string]any{"email": "me@example.com", "nonce": "other"}},
		"wrong state":         {claims: map[string]any{"email": "me@example.com"}, breakState: true},
		"another client":      {claims: map[string]any{"email": "me@example.com", "aud": "other"}},
	} {
		browser, status := signIn(c.claims, c.breakState)
		if status != http.StatusForbidden || a.do(browser, http.MethodGet, "/", nil).status != http.StatusSeeOther {
			t.Errorf("%s: callback = %d", name, status)
		}
	}

	browser, status := signIn(map[string]any{"email": "Me@Example.com", "email_verified": true}, false)
	if status != http.StatusSeeOther || a.do(browser, http.MethodGet, "/", nil).status != http.StatusOK {
		t.Fatalf("allowed address: callback = %d", status)
	}

	// Taking the address off the list ends its session.
	cfg, err := a.service.OIDCConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cfg.AllowedEmails = []string{"someone-else@example.com"}
	if err := a.service.SaveOIDCConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := a.do(browser, http.MethodGet, "/", nil).status; got != http.StatusSeeOther {
		t.Errorf("removed address still signed in: %d", got)
	}
}

func TestSignInPageWhileTheProviderIsDown(t *testing.T) {
	a := newApp(t)
	a.setup()
	provider := newFakeProvider(t)
	cfg := auth.OIDCConfig{
		Issuer: provider.url, ClientID: "stack", ClientSecret: "s",
		RedirectURL: a.url + "/auth/callback", AllowedEmails: []string{"me@example.com"},
	}
	if err := a.service.SaveOIDCConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Issuer, cfg.ClientSecret = "http://127.0.0.1:1", ""
	if err := a.service.SaveOIDCConfig(context.Background(), cfg); err == nil {
		t.Error("the old secret was reused for another provider")
	}
	restarted := auth.New(a.db) // nothing cached, as after a restart
	if _, err := restarted.OIDCConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := a.get("/auth/login"); res.status != http.StatusOK || !strings.Contains(res.body, "Recovery code") {
		t.Errorf("sign-in page = %d", res.status)
	}
}
