// Package auth decides who is asking: the setup token and recovery codes,
// browser sessions, OIDC sign-in and API tokens.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// How a principal signed in.
const (
	ViaRecovery = "recovery"
	ViaOIDC     = "oidc"
	ViaToken    = "token"
)

// What an API token may do. A session may do all of it.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
	ScopeExec  = "exec" // shells into containers; never implied by write
)

// Scopes lists every scope.
var Scopes = []string{ScopeRead, ScopeWrite, ScopeExec}

const (
	tokenPrefix       = "vgst_"
	numRecoveryCodes  = 10
	settingSetupToken = "setup_token"
)

// ErrWrongCode is a setup token or recovery code that does not work.
var ErrWrongCode = errors.New("wrong or already used")

// Principal is who a request comes from.
type Principal struct {
	Name   string
	Via    string
	Scopes []string
}

// IsSession reports whether this is a signed-in person, not an API token.
func (p Principal) IsSession() bool { return p.Via != ViaToken }

// Can reports whether the principal holds scope.
func (p Principal) Can(scope string) bool { return slices.Contains(p.Scopes, scope) }

type contextKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// From returns the principal of a request that was let in.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(Principal)
	return p, ok
}

// Service is the server's sign-in logic over its database.
type Service struct {
	db *store.Store

	mu    sync.Mutex // guards setup and the cached provider
	cache *provider
}

// New returns a Service on db.
func New(db *store.Store) *Service { return &Service{db: db} }

// randomText returns n random bytes as lower-case base32 text.
func randomText(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on the platforms this runs on
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func randomSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// hash is how secrets are stored. They are long and random, so a fast hash is
// enough: there is nothing to guess.
func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// SetupDone reports whether recovery codes exist. Until they do, only the
// setup page is open.
func (s *Service) SetupDone(ctx context.Context) (bool, error) {
	total, _, err := s.db.RecoveryCodes(ctx)
	return total > 0, err
}

// SetupToken returns the token that proves whoever runs setup can read the
// server's log, creating it on first use.
func (s *Service) SetupToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, err := s.db.Setting(ctx, settingSetupToken)
	if err != nil || token != "" {
		return token, err
	}
	token = randomText(20)
	return token, s.db.SetSetting(ctx, settingSetupToken, token)
}

// Setup checks the setup token and returns the first recovery codes. It works
// once.
func (s *Service) Setup(ctx context.Context, token string) ([]string, error) {
	want, err := s.SetupToken(ctx)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(want)) != 1 {
		return nil, ErrWrongCode
	}
	codes, err := s.newCodes(ctx, true)
	if err != nil {
		return nil, err
	}
	return codes, s.db.SetSetting(ctx, settingSetupToken, "")
}

// NewRecoveryCodes replaces every code. Sessions the old ones started end.
func (s *Service) NewRecoveryCodes(ctx context.Context) ([]string, error) {
	return s.newCodes(ctx, false)
}

func (s *Service) newCodes(ctx context.Context, onlyFirst bool) ([]string, error) {
	codes := make([]string, numRecoveryCodes)
	hashes := make([]string, numRecoveryCodes)
	for i := range codes {
		text := randomText(10) // 80 bits, 16 characters
		codes[i] = text[:4] + "-" + text[4:8] + "-" + text[8:12] + "-" + text[12:]
		hashes[i] = hash(text)
	}
	return codes, s.db.ReplaceRecoveryCodes(ctx, hashes, onlyFirst)
}

// UseRecoveryCode spends a code. Case, spaces and dashes don't matter.
func (s *Service) UseRecoveryCode(ctx context.Context, code string) error {
	text := strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(code))
	ok, err := s.db.UseRecoveryCode(ctx, hash(text))
	if err != nil {
		return err
	}
	if !ok {
		return ErrWrongCode
	}
	return nil
}

// Recover removes every recovery code and session and returns a new setup
// token, for when nobody can sign in. It needs access to the database itself.
func (s *Service) Recover(ctx context.Context) (string, error) {
	if err := s.db.ResetAccess(ctx); err != nil {
		return "", err
	}
	if err := s.db.SetSetting(ctx, settingSetupToken, ""); err != nil {
		return "", err
	}
	token, err := s.SetupToken(ctx)
	if err != nil {
		return "", err
	}
	return token, s.db.AddEvent(ctx, store.Event{Actor: "command line", Action: "access.reset"})
}

// NewToken creates an API token and returns its secret, which is not stored.
func (s *Service) NewToken(ctx context.Context, name string, scopes []string) (string, store.Token, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return "", store.Token{}, errors.New("a name of 1 to 64 characters is required")
	}
	var chosen []string
	for _, scope := range Scopes { // in a fixed order, without duplicates
		if slices.Contains(scopes, scope) {
			chosen = append(chosen, scope)
		}
	}
	for _, scope := range scopes {
		if !slices.Contains(Scopes, scope) {
			return "", store.Token{}, fmt.Errorf("unknown scope %q", scope)
		}
	}
	if len(chosen) == 0 {
		return "", store.Token{}, errors.New("at least one scope is required")
	}
	secret := tokenPrefix + randomSecret()
	token, err := s.db.AddToken(ctx, name, hash(secret), chosen)
	if errors.Is(err, store.ErrExists) {
		return "", store.Token{}, fmt.Errorf("a token called %q already exists: %w", name, err)
	}
	return secret, token, err
}

// Authenticate identifies a request by its API token or, without an
// Authorization header, by its session cookie.
func (s *Service) Authenticate(r *http.Request) (Principal, bool) {
	ctx := r.Context()
	if header := r.Header.Get("Authorization"); header != "" {
		secret, found := strings.CutPrefix(header, "Bearer ")
		if !found || !strings.HasPrefix(secret, tokenPrefix) {
			return Principal{}, false
		}
		token, err := s.db.UseToken(ctx, hash(secret))
		if err != nil {
			logLookup("api token", err)
			return Principal{}, false
		}
		return Principal{Name: "token " + token.Name, Via: ViaToken, Scopes: token.Scopes}, true
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return Principal{}, false
	}
	session, err := s.db.Session(ctx, hash(cookie.Value))
	if err != nil {
		logLookup("session", err)
		return Principal{}, false
	}
	// Taking an address off the list ends its sessions, not just later sign-ins.
	if session.Via == ViaOIDC {
		cfg, err := s.OIDCConfig(ctx)
		if err != nil || !cfg.Allows(session.Identity) {
			logLookup("OIDC settings", err)
			return Principal{}, false
		}
	}
	return Principal{Name: session.Identity, Via: session.Via, Scopes: Scopes}, true
}

func logLookup(what string, err error) {
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("look up "+what, "err", err)
	}
}

// Audit records something p did. A failure is logged, not returned: the thing
// has already happened.
func (s *Service) Audit(r *http.Request, actor, action, detail string) {
	source, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		source = r.RemoteAddr
	}
	event := store.Event{Actor: actor, Action: action, Detail: detail, Source: source}
	if err := s.db.AddEvent(context.WithoutCancel(r.Context()), event); err != nil {
		slog.Error("audit", "action", action, "err", err)
	}
}

// Slow costs a wrong guess a little time.
func Slow(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
}
