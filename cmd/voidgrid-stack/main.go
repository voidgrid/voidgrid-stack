// Command voidgrid-stack manages Docker Compose stacks. One binary runs as
// the server (UI, API, database) or as the agent on each Docker host.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/version"
)

const (
	defaultListenAddr = "127.0.0.1:8800"
	shutdownTimeout   = 10 * time.Second
)

var errUsage = errors.New("usage: voidgrid-stack server|agent|version")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errUsage
	}
	switch args[0] {
	case "server":
		addr := os.Getenv("VGST_LISTEN_ADDR")
		if addr == "" {
			addr = defaultListenAddr
		}
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		slog.Info("server listening", "version", version.Version, "addr", ln.Addr().String())
		return serve(ctx, ln)
	case "agent":
		slog.Info("agent started; it has no features yet", "version", version.Version)
		<-ctx.Done()
		return nil
	case "version":
		_, err := fmt.Fprintln(out, version.Version)
		return err
	default:
		return errUsage
	}
}

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// serve runs the HTTP server on ln until ctx is cancelled, then shuts it down.
func serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           handler(),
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
