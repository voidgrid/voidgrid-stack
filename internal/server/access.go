package server

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
)

// open reports whether a path works without signing in: health, the styles,
// setup and sign-in. Everything else, present or future, is closed.
func open(path string) bool {
	switch path {
	case "/healthz", "/setup", "/auth/login", "/auth/start", "/auth/callback", "/auth/recovery", "/auth/logout":
		return true
	}
	return strings.HasPrefix(path, "/static/")
}

// requireAccess lets a request through only if its path is open or its caller
// is known and allowed. Until setup is done, pages lead to it.
func requireAccess(service *auth.Service, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/healthz" || strings.HasPrefix(path, "/static/") || path == "/setup" {
			next.ServeHTTP(w, r)
			return
		}
		isAPI := strings.HasPrefix(path, "/api/")
		done, err := service.SetupDone(r.Context())
		if err != nil {
			slog.Error("check setup", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !done {
			if isAPI {
				http.Error(w, "setup is not finished", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		if open(path) {
			next.ServeHTTP(w, r)
			return
		}
		who, ok := service.Authenticate(r)
		switch {
		case !ok && isAPI:
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "not signed in", http.StatusUnauthorized)
		case !ok:
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		case !isAPI && !who.IsSession():
			http.Error(w, "API tokens work on /api/ only", http.StatusForbidden)
		case !who.Can(scopeFor(r.Method)):
			http.Error(w, "this token lacks the "+scopeFor(r.Method)+" scope", http.StatusForbidden)
		default:
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), who)))
		}
	})
}

func scopeFor(method string) string {
	if method == http.MethodGet || method == http.MethodHead {
		return auth.ScopeRead
	}
	return auth.ScopeWrite
}
