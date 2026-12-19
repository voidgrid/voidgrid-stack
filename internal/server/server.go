// Package server is the server role: the web UI and, later, the API.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/api"
	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/config"
	"github.com/voidgrid/voidgrid-stack/internal/csp"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/store"
	"github.com/voidgrid/voidgrid-stack/internal/version"
	"github.com/voidgrid/voidgrid-stack/internal/web"
)

const shutdownTimeout = 10 * time.Second

// Run opens the database, listens and serves until ctx is cancelled.
func Run(ctx context.Context, cfg config.Server) (err error) {
	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	// The rules that come with the program are saved once, then belong to the user.
	if err := db.SeedRules(ctx, rules.Defaults()); err != nil {
		return err
	}

	// The CA signs agents' certificates when they are approved; make it now so
	// a problem with the data directory shows at the start.
	ca, err := pki.LoadOrCreateCA(cfg.DataDir)
	if err != nil {
		return err
	}
	registryCert, err := pki.LoadOrCreateRegistryCert(cfg.DataDir)
	if err != nil {
		return err
	}
	agents := registry.New(db, registryCert, ca)
	clientCert, err := ca.LoadOrCreateClientCert(cfg.DataDir)
	if err != nil {
		return err
	}

	var listen net.ListenConfig
	ln, err := listen.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	registerLn, err := listen.Listen(ctx, "tcp", cfg.RegisterAddr)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	slog.Info("server listening", "version", version.Version, "addr", ln.Addr().String(),
		"registration", registerLn.Addr().String(), "data", cfg.DataDir)
	service := auth.New(db)
	if err := announceSetup(ctx, service); err != nil {
		return err
	}

	// Either port failing stops both.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Jobs are followed until the server stops, so it shares the context that either port failing ends.
	hosts := fleet.New(ctx, db, ca, clientCert)
	registered := make(chan error, 1)
	go func() {
		defer cancel()
		registered <- agents.Serve(ctx, registerLn)
	}()
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		hosts.Run(ctx)
	}()
	err = serve(ctx, ln, handler(service, db, agents, hosts))
	cancel()
	<-polled // before the database closes
	return errors.Join(err, <-registered)
}

// announceSetup logs the setup token while setup is still to be done.
func announceSetup(ctx context.Context, service *auth.Service) error {
	done, err := service.SetupDone(ctx)
	if err != nil || done {
		return err
	}
	token, err := service.SetupToken(ctx)
	if err != nil {
		return err
	}
	slog.Warn("setup is not done; open /setup and enter the token", "setup_token", token)
	return nil
}

// maxBody is more than any form or API request here needs.
const maxBody = 1 << 20

// handler routes requests.
func handler(service *auth.Service, db *store.Store, agents *registry.Registry, hosts *fleet.Fleet) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(r.Context()); err != nil {
			slog.Error("health check", "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	web.Register(mux, service, db, agents, hosts)
	api.Register(mux, service, db, agents, hosts)
	// Refuses a browser's cross-site form posts; requests from scripts carry no
	// origin and pass, then need a token.
	csrf := http.NewCrossOriginProtection()
	return secureHeaders(csrf.Handler(http.MaxBytesHandler(requireAccess(service, mux), maxBody)))
}

// secureHeaders limits what a browser may do with any response. Everything the
// pages use is served by this server, apart from the empty data: icon.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		nonce, err := csp.NewNonce()
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// Styles are the server's own, and those the editor adds, which carry the nonce.
		h.Set("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'nonce-"+nonce+"'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		r = r.WithContext(csp.With(r.Context(), nonce))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// serve runs the HTTP server on ln until ctx is cancelled, then shuts it down.
func serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
