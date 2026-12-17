package auth

import (
	"net/http"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	sessionCookie = "vgst_session"
	sessionMaxAge = 30 * 24 * time.Hour
)

// newCookie is HttpOnly, SameSite=Lax and Secure. Secure is dropped only for a
// request that did not arrive over HTTPS, directly or through a reverse proxy:
// a browser would discard the cookie, and the UI must work on a LAN with
// nothing in front of it.
func newCookie(r *http.Request, name, value string, maxAge time.Duration) *http.Cookie {
	c := &http.Cookie{
		Name: name, Value: value, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(maxAge.Seconds()),
	}
	if maxAge < 0 {
		c.MaxAge = -1
	}
	if r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		c.Secure = false
	}
	return c
}

// SignIn starts a session for identity and sets its cookie.
func (s *Service) SignIn(w http.ResponseWriter, r *http.Request, identity, via string) error {
	secret := randomSecret()
	err := s.db.AddSession(r.Context(), hash(secret), store.Session{Identity: identity, Via: via}, time.Now().Add(sessionMaxAge))
	if err != nil {
		return err
	}
	http.SetCookie(w, newCookie(r, sessionCookie, secret, sessionMaxAge))
	return nil
}

// SignOut ends the request's session on the server and in the browser.
func (s *Service) SignOut(w http.ResponseWriter, r *http.Request) error {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if err := s.db.DeleteSession(r.Context(), hash(cookie.Value)); err != nil {
			return err
		}
	}
	http.SetCookie(w, newCookie(r, sessionCookie, "", -1))
	return nil
}
