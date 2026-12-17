package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	settingOIDC       = "oidc"
	settingOIDCKey    = "oidc_client_secret"
	cookieState       = "vgst_oidc_state"
	cookieVerifier    = "vgst_oidc_verifier"
	cookieNonce       = "vgst_oidc_nonce"
	transientMaxAge   = 5 * time.Minute
	providerTimeout   = 15 * time.Second
	callbackPathValue = "/auth/callback"
)

// OIDCConfig is the provider to sign in with. An empty Issuer means OIDC is off.
type OIDCConfig struct {
	Issuer        string   `json:"issuer"`
	ClientID      string   `json:"client_id"`
	ClientSecret  string   `json:"-"` // saved under its own setting
	RedirectURL   string   `json:"redirect_url"`
	AllowedEmails []string `json:"allowed_emails"`
}

// Enabled reports whether OIDC sign-in is on.
func (c OIDCConfig) Enabled() bool { return c.Issuer != "" }

// Allows reports whether email may sign in.
func (c OIDCConfig) Allows(email string) bool {
	for _, allowed := range c.AllowedEmails {
		if strings.EqualFold(allowed, email) {
			return true
		}
	}
	return false
}

type provider struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

// OIDCConfig returns the saved settings.
func (s *Service) OIDCConfig(ctx context.Context) (OIDCConfig, error) {
	var cfg OIDCConfig
	raw, err := s.db.Setting(ctx, settingOIDC)
	if err != nil || raw == "" {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return OIDCConfig{}, fmt.Errorf("stored OIDC settings: %w", err)
	}
	cfg.ClientSecret, err = s.db.Setting(ctx, settingOIDCKey)
	return cfg, err
}

// SaveOIDCConfig checks cfg, including that the provider answers, and saves it.
// An empty client secret keeps the saved one. A zero Issuer turns OIDC off.
func (s *Service) SaveOIDCConfig(ctx context.Context, cfg OIDCConfig) error {
	old, err := s.OIDCConfig(ctx)
	if err != nil {
		return err
	}
	var built *provider
	if cfg.Enabled() {
		// A secret is only reused for the provider it was issued by.
		if cfg.ClientSecret == "" && cfg.Issuer == old.Issuer {
			cfg.ClientSecret = old.ClientSecret
		}
		var allowed []string
		for _, e := range cfg.AllowedEmails {
			if e = strings.TrimSpace(e); e != "" {
				allowed = append(allowed, e)
			}
		}
		cfg.AllowedEmails = allowed
		if len(allowed) == 0 {
			return errors.New("at least one allowed email address is required")
		}
		if cfg.ClientID == "" || cfg.ClientSecret == "" {
			return errors.New("client ID and client secret are required")
		}
		redirect, err := url.Parse(cfg.RedirectURL)
		if err != nil || (redirect.Scheme != "https" && redirect.Scheme != "http") || redirect.Host == "" || redirect.Path != callbackPathValue {
			return fmt.Errorf("redirect URL must be a full address ending in %s", callbackPathValue)
		}
		if built, err = discover(ctx, cfg); err != nil {
			return err
		}
	} else {
		cfg = OIDCConfig{}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.db.SetSetting(ctx, settingOIDCKey, cfg.ClientSecret); err != nil {
		return err
	}
	if err := s.db.SetSetting(ctx, settingOIDC, string(raw)); err != nil {
		return err
	}
	s.cache = built
	return nil
}

func discover(ctx context.Context, cfg OIDCConfig) (*provider, error) {
	// The provider keeps this client to fetch its signing keys later, so the
	// time limit is on the client and not on a context that would be cancelled.
	ctx = oidc.ClientContext(context.WithoutCancel(ctx), &http.Client{Timeout: providerTimeout})
	found, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("reach the provider at %s: %w", cfg.Issuer, err)
	}
	return &provider{
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL,
			Endpoint: found.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email"},
		},
		verifier: found.VerifierContext(ctx, &oidc.Config{ClientID: cfg.ClientID}),
	}, nil
}

// provider returns the configured provider, contacting it the first time it is
// needed: the server starts, and recovery codes work, while it is down.
func (s *Service) provider(ctx context.Context) (*provider, OIDCConfig, error) {
	cfg, err := s.OIDCConfig(ctx)
	if err != nil || !cfg.Enabled() {
		return nil, cfg, errors.Join(err, errors.New("OIDC is not set up"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		if s.cache, err = discover(ctx, cfg); err != nil {
			return nil, cfg, err
		}
	}
	return s.cache, cfg, nil
}

// StartOIDC sends the browser to the provider.
func (s *Service) StartOIDC(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.provider(r.Context())
	if err != nil {
		return err
	}
	state, verifier, nonce := randomSecret(), oauth2.GenerateVerifier(), randomSecret()
	for name, value := range map[string]string{cookieState: state, cookieVerifier: verifier, cookieNonce: nonce} {
		http.SetCookie(w, newCookie(r, name, value, transientMaxAge))
	}
	http.Redirect(w, r, p.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), http.StatusSeeOther)
	return nil
}

// CompleteOIDC handles the provider's redirect back and signs the user in. It
// returns their email address.
func (s *Service) CompleteOIDC(w http.ResponseWriter, r *http.Request) (string, error) {
	values := map[string]string{}
	for _, name := range []string{cookieState, cookieVerifier, cookieNonce} {
		c, err := r.Cookie(name)
		if err != nil || c.Value == "" {
			return "", errors.New("the sign-in expired; try again")
		}
		values[name] = c.Value
		http.SetCookie(w, newCookie(r, name, "", -1))
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(values[cookieState])) != 1 {
		return "", errors.New("the sign-in does not match this browser; try again")
	}
	if refused := r.URL.Query().Get("error"); refused != "" {
		return "", fmt.Errorf("the provider refused: %q", refused)
	}
	p, cfg, err := s.provider(r.Context())
	if err != nil {
		return "", err
	}
	ctx := oidc.ClientContext(r.Context(), &http.Client{Timeout: providerTimeout})
	token, err := p.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(values[cookieVerifier]))
	if err != nil {
		return "", fmt.Errorf("exchange the code: %w", err)
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return "", errors.New("the provider returned no ID token")
	}
	idToken, err := p.verifier.Verify(ctx, raw)
	if err != nil {
		return "", fmt.Errorf("verify the ID token: %w", err)
	}
	if idToken.Nonce != values[cookieNonce] {
		return "", errors.New("the ID token is for a different sign-in")
	}
	var claims struct {
		Email string `json:"email"`
		// Not every provider sends it; only an outright "false" is refused.
		EmailVerified *bool `json:"email_verified"`
	}
	if err := idToken.Claims(&claims); err != nil || claims.Email == "" {
		return "", errors.Join(errors.New("the provider returned no email address"), err)
	}
	if claims.EmailVerified != nil && !*claims.EmailVerified {
		return "", fmt.Errorf("the provider has not verified %q", claims.Email)
	}
	if !cfg.Allows(claims.Email) {
		return "", fmt.Errorf("%q is not an allowed email address", claims.Email)
	}
	return claims.Email, s.SignIn(w, r, claims.Email, ViaOIDC)
}
