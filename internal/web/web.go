// Package web renders the server's pages. Templates and styles are embedded in
// the binary, so a page needs nothing from anywhere else. The server has already
// identified the caller of every page except setup and sign-in.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/csp"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
	"github.com/voidgrid/voidgrid-stack/internal/version"
)

//go:embed templates static
var files embed.FS

var funcs = template.FuncMap{
	// when shows a time on a 24-hour clock, in the server's TZ.
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04 MST")
	},
	"join":       strings.Join,
	"short":      short,
	"stackValue": stackValue,
	// counts is a stack's running containers and all of them.
	"counts": func(s stacks.Stack) []int {
		running, total := s.Running()
		return []int{running, total}
	},
}

var pages = func() map[string]*template.Template {
	out := map[string]*template.Template{}
	for _, name := range []string{"hosts", "stacks", "stack", "logs", "edit", "apply", "updates", "snapshot", "rules", "available", "batch", "containers", "jobs", "job", "confirm", "error", "setup", "signin", "settings", "tokens", "audit"} {
		out[name] = template.Must(template.New(name).Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/"+name+".html"))
	}
	return out
}()

// page is what every template gets.
type page struct {
	Title   string
	Nav     string
	Version string
	// Assets changes whenever a static file does; it is the ?v= on their URLs.
	Assets string
	User   string // "" when not signed in
	Error  string
	Notice string
	Data   any
	// Nonce is the request's CSP nonce, for scripts that add styles.
	Nonce string
}

type ui struct {
	auth   *auth.Service
	db     *store.Store
	agents *registry.Registry
	fleet  *fleet.Fleet
}

// assetVersion is a short hash of every embedded static file. Pages put it on the
// URLs of their stylesheet and scripts, so a browser can keep them until one changes.
var assetVersion = sync.OnceValue(func() string {
	h := sha256.New()
	_ = fs.WalkDir(files, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(path)
		if err == nil {
			h.Write([]byte(path))
			h.Write(b)
		}
		return err
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
})

// cacheStatic lets browsers keep a versioned static file for good. Embedded files
// carry no modification time, so without this every page load would fetch the
// stylesheet again, and the page would paint unthemed until it arrived.
func cacheStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == assetVersion() {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// Register adds the pages and their static files to mux.
func Register(mux *http.ServeMux, service *auth.Service, db *store.Store, agents *registry.Registry, fl *fleet.Fleet) {
	static, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	u := &ui{auth: service, db: db, agents: agents, fleet: fl}
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(static))))
	mux.HandleFunc("GET /{$}", u.hosts)
	mux.HandleFunc("GET /stacks", u.stacks)
	mux.HandleFunc("GET /stack", u.stack)
	mux.HandleFunc("GET /stack/logs", u.logs)
	mux.HandleFunc("GET /stack/logs/snapshot", u.snapshot)
	mux.HandleFunc("GET /stack/edit", u.edit)
	mux.HandleFunc("POST /stack/edit/review", u.review)
	mux.HandleFunc("POST /stack/edit/save", u.save)
	mux.HandleFunc("GET /stack/apply", u.applyPage)
	mux.HandleFunc("POST /stack/apply", u.apply)
	mux.HandleFunc("GET /stack/updates", u.updatesPage)
	mux.HandleFunc("POST /stack/update", u.update)
	mux.HandleFunc("POST /stack/rollback", u.rollback)
	mux.HandleFunc("GET /updates", u.availablePage)
	mux.HandleFunc("POST /updates/batch", u.startBatch)
	mux.HandleFunc("GET /updates/batch", u.batchPage)
	mux.HandleFunc("POST /stack/ingress", u.setIngress)
	mux.HandleFunc("GET /rules", u.rulesPage)
	mux.HandleFunc("POST /rules/save", u.saveRule)
	mux.HandleFunc("POST /rules/delete", u.deleteRule)
	mux.HandleFunc("POST /rules/restore", u.restoreRules)
	mux.HandleFunc("POST /stack/waive", u.waive)
	mux.HandleFunc("POST /stack/unwaive", u.unwaive)
	mux.HandleFunc("GET /containers", u.containers)
	mux.HandleFunc("POST /jobs", u.startJob)
	mux.HandleFunc("GET /jobs", u.jobs)
	mux.HandleFunc("GET /jobs/{id}", u.job)
	mux.HandleFunc("POST /stack/profiles", u.setProfiles)
	mux.HandleFunc("POST /hosts/join-token", u.newJoinToken)
	mux.HandleFunc("POST /registrations/{id}/approve", u.approve)
	mux.HandleFunc("POST /registrations/{id}/reject", u.reject)
	mux.HandleFunc("POST /registrations/{id}/forget", u.forget)
	mux.HandleFunc("POST /hosts/{id}", u.editHost)
	mux.HandleFunc("POST /hosts/{id}/remove", u.removeHost)

	mux.HandleFunc("GET /setup", u.setupForm)
	mux.HandleFunc("POST /setup", u.setup)
	mux.HandleFunc("GET /auth/login", func(w http.ResponseWriter, r *http.Request) { u.signInPage(w, r, http.StatusOK, "") })
	mux.HandleFunc("GET /auth/start", u.startOIDC)
	mux.HandleFunc("GET /auth/callback", u.callback)
	mux.HandleFunc("POST /auth/recovery", u.recovery)
	mux.HandleFunc("POST /auth/logout", u.logout)

	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) { u.settings(w, r, http.StatusOK, page{}) })
	mux.HandleFunc("POST /settings/oidc", u.saveOIDC)
	mux.HandleFunc("POST /settings/recovery-codes", u.newCodes)
	mux.HandleFunc("GET /tokens", func(w http.ResponseWriter, r *http.Request) { u.tokens(w, r, http.StatusOK, page{}, "") })
	mux.HandleFunc("POST /tokens", u.newToken)
	mux.HandleFunc("POST /tokens/{id}/revoke", u.revokeToken)
	mux.HandleFunc("GET /audit", u.auditPage)
}

// render builds the whole page before sending any of it, so a template error
// gives a 500 and not half a page. Pages are never cached: some show secrets.
func (u *ui) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	p.Version = version.Version
	p.Assets = assetVersion()
	p.Nonce = csp.Nonce(r.Context())
	if who, ok := auth.From(r.Context()); ok {
		p.User = who.Name
	}
	var buf bytes.Buffer
	if err := pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if _, err := buf.WriteTo(w); err != nil {
		slog.Debug("write page", "err", err)
	}
}

func fail(w http.ResponseWriter, err error) {
	slog.Error("page", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

type setupData struct{ Codes []string }

func (u *ui) setupForm(w http.ResponseWriter, r *http.Request) {
	done, err := u.auth.SetupDone(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if done {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	u.render(w, r, http.StatusOK, "setup", page{Title: "Setup", Data: setupData{}})
}

func (u *ui) setup(w http.ResponseWriter, r *http.Request) {
	codes, err := u.auth.Setup(r.Context(), r.PostFormValue("token"))
	switch {
	case errors.Is(err, auth.ErrWrongCode):
		auth.Slow(r.Context())
		u.auth.Audit(r, "unknown", "setup.refused", "")
		u.render(w, r, http.StatusForbidden, "setup", page{Title: "Setup", Error: "Wrong setup token.", Data: setupData{}})
		return
	case errors.Is(err, store.ErrExists):
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	case err != nil:
		fail(w, err)
		return
	}
	// Whoever holds the setup token is the operator: sign them in.
	if err := u.auth.SignIn(w, r, "recovery code", auth.ViaRecovery); err != nil {
		fail(w, err)
		return
	}
	u.auth.Audit(r, "recovery code", "setup.completed", "")
	u.render(w, r, http.StatusOK, "setup", page{Title: "Setup", Data: setupData{Codes: codes}})
}

func (u *ui) signInPage(w http.ResponseWriter, r *http.Request, status int, message string) {
	cfg, err := u.auth.OIDCConfig(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, status, "signin", page{Title: "Sign in", Error: message, Data: cfg.Enabled()})
}

func (u *ui) startOIDC(w http.ResponseWriter, r *http.Request) {
	if err := u.auth.StartOIDC(w, r); err != nil {
		slog.Warn("start OIDC sign-in", "err", err)
		u.signInPage(w, r, http.StatusBadGateway, "Single sign-on is unavailable. Use a recovery code.")
	}
}

func (u *ui) callback(w http.ResponseWriter, r *http.Request) {
	email, err := u.auth.CompleteOIDC(w, r)
	if err != nil {
		u.auth.Audit(r, "unknown", "signin.refused", err.Error())
		u.signInPage(w, r, http.StatusForbidden, "Sign-in failed: "+err.Error())
		return
	}
	u.auth.Audit(r, email, "signin.oidc", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (u *ui) recovery(w http.ResponseWriter, r *http.Request) {
	err := u.auth.UseRecoveryCode(r.Context(), r.PostFormValue("code"))
	if errors.Is(err, auth.ErrWrongCode) {
		auth.Slow(r.Context())
		u.auth.Audit(r, "unknown", "signin.refused", "recovery code")
		u.signInPage(w, r, http.StatusForbidden, "Wrong or already used recovery code.")
		return
	}
	if err == nil {
		err = u.auth.SignIn(w, r, "recovery code", auth.ViaRecovery)
	}
	if err != nil {
		fail(w, err)
		return
	}
	u.auth.Audit(r, "recovery code", "signin.recovery", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (u *ui) logout(w http.ResponseWriter, r *http.Request) {
	who, signedIn := u.auth.Authenticate(r)
	if err := u.auth.SignOut(w, r); err != nil {
		fail(w, err)
		return
	}
	if signedIn {
		u.auth.Audit(r, who.Name, "signout", "")
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

type settingsData struct {
	OIDC          auth.OIDCConfig
	Emails        string
	HasSecret     bool
	Total, Unused int
	Codes         []string
	CallbackURL   string // the redirect URL to register, from the address in use
}

func (u *ui) settings(w http.ResponseWriter, r *http.Request, status int, p page) {
	data, _ := p.Data.(settingsData)
	if data.OIDC.Issuer == "" && p.Error == "" {
		cfg, err := u.auth.OIDCConfig(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		data.OIDC, data.HasSecret = cfg, cfg.ClientSecret != ""
	}
	data.OIDC.ClientSecret = "" // never sent back to the browser
	data.Emails = strings.Join(data.OIDC.AllowedEmails, ", ")
	data.CallbackURL = callbackURL(r)
	var err error
	if data.Total, data.Unused, err = u.db.RecoveryCodes(r.Context()); err != nil {
		fail(w, err)
		return
	}
	p.Title, p.Nav, p.Data = "Settings", "settings", data
	u.render(w, r, status, "settings", p)
}

// callbackURL is the redirect URL to register with the provider, built from the
// address the page was opened at. Behind a proxy that rewrites the host, the
// public address may differ, so the settings page says to check it.
func callbackURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/auth/callback"
}

func (u *ui) saveOIDC(w http.ResponseWriter, r *http.Request) {
	var cfg auth.OIDCConfig
	if r.PostFormValue("enabled") != "" {
		cfg = auth.OIDCConfig{
			Issuer:        strings.TrimSpace(r.PostFormValue("issuer")),
			ClientID:      strings.TrimSpace(r.PostFormValue("client_id")),
			ClientSecret:  r.PostFormValue("client_secret"),
			RedirectURL:   strings.TrimSpace(r.PostFormValue("redirect_url")),
			AllowedEmails: strings.Split(r.PostFormValue("allowed_emails"), ","),
		}
		if cfg.Issuer == "" {
			u.settings(w, r, http.StatusBadRequest, page{Error: "Issuer URL is required.", Data: settingsData{OIDC: cfg}})
			return
		}
	}
	if err := u.auth.SaveOIDCConfig(r.Context(), cfg); err != nil {
		u.settings(w, r, http.StatusBadRequest, page{Error: "Not saved: " + err.Error(), Data: settingsData{OIDC: cfg}})
		return
	}
	who, _ := auth.From(r.Context())
	detail := "off"
	if cfg.Enabled() {
		detail = cfg.Issuer
	}
	u.auth.Audit(r, who.Name, "oidc.saved", detail)
	u.settings(w, r, http.StatusOK, page{Notice: "Saved."})
}

func (u *ui) newCodes(w http.ResponseWriter, r *http.Request) {
	who, _ := auth.From(r.Context())
	codes, err := u.auth.NewRecoveryCodes(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	// The old codes' sessions are gone, this one too if a code started it.
	if who.Via == auth.ViaRecovery {
		if err := u.auth.SignIn(w, r, who.Name, who.Via); err != nil {
			fail(w, err)
			return
		}
	}
	u.auth.Audit(r, who.Name, "recovery_codes.replaced", "")
	u.settings(w, r, http.StatusOK, page{Data: settingsData{Codes: codes}})
}

type tokensData struct {
	Tokens []store.Token
	Secret string
	Scopes []string
}

func (u *ui) tokens(w http.ResponseWriter, r *http.Request, status int, p page, secret string) {
	tokens, err := u.db.Tokens(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	p.Title, p.Nav, p.Data = "API tokens", "tokens", tokensData{Tokens: tokens, Secret: secret, Scopes: auth.Scopes}
	u.render(w, r, status, "tokens", p)
}

func (u *ui) newToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	secret, token, err := u.auth.NewToken(r.Context(), r.PostForm.Get("name"), r.PostForm["scope"])
	if err != nil {
		u.tokens(w, r, http.StatusBadRequest, page{Error: err.Error()}, "")
		return
	}
	who, _ := auth.From(r.Context())
	u.auth.Audit(r, who.Name, "token.created", token.Name)
	u.tokens(w, r, http.StatusOK, page{}, secret)
}

func (u *ui) revokeToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name, err := u.db.DeleteToken(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	who, _ := auth.From(r.Context())
	u.auth.Audit(r, who.Name, "token.revoked", name)
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}

func (u *ui) auditPage(w http.ResponseWriter, r *http.Request) {
	events, err := u.db.Events(r.Context(), 200)
	if err != nil {
		fail(w, err)
		return
	}
	u.render(w, r, http.StatusOK, "audit", page{Title: "Audit", Nav: "audit", Data: events})
}
