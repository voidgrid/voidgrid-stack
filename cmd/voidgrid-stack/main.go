// Command voidgrid-stack manages Docker Compose stacks. One binary runs as
// the server (UI, API, database) or as the agent on each Docker host.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // so TZ works in the image

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/config"
	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/server"
	"github.com/voidgrid/voidgrid-stack/internal/store"
	"github.com/voidgrid/voidgrid-stack/internal/version"
)

var errUsage = errors.New("usage: voidgrid-stack server|agent|recover|version")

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
		return server.Run(ctx, config.LoadServer(os.Getenv))
	case "agent":
		return runAgent(ctx, config.LoadAgent(os.Getenv))
	case "recover":
		return recoverAccess(ctx, config.LoadServer(os.Getenv), out)
	case "version":
		_, err := fmt.Fprintln(out, version.Version)
		return err
	default:
		return errUsage
	}
}

// recoverAccess is for when nobody can sign in. Run it inside the server's
// container; it works while the server is running.
func recoverAccess(ctx context.Context, cfg config.Server, out io.Writer) (err error) {
	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	token, err := auth.New(db).Recover(ctx)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Recovery codes and sessions removed. Open /setup and enter this token:\n%s\n", token)
	return err
}

// runAgent serves the server's calls, registering first if not yet approved.
func runAgent(ctx context.Context, cfg config.Agent) (err error) {
	a, err := agent.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("VGSTACK_AGENT_LISTEN: %w", err)
	}
	server := a.Server(agent.Host{DockerSocket: cfg.DockerSocket, StackDirs: cfg.StackDirs})
	defer server.Stop()

	if a.ID() == "" {
		register, err := registration(cfg, lis)
		if err != nil {
			return errors.Join(err, lis.Close())
		}
		go func() {
			if err := a.Register(ctx, register); err != nil && ctx.Err() == nil {
				slog.Error("registration stopped", "err", err)
			}
		}()
	}

	served := make(chan error, 1)
	go func() { served <- server.Serve(lis) }()
	slog.Info("agent listening", "version", version.Version, "addr", lis.Addr().String(),
		"id", a.ID(), "fingerprint", a.Fingerprint())
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		return nil
	}
}

// registration is what an agent that is not yet approved needs.
func registration(cfg config.Agent, lis net.Listener) (agent.RegisterConfig, error) {
	out := agent.RegisterConfig{Server: cfg.Server}
	if cfg.Server == "" || cfg.Token == "" {
		return out, errors.New("set VGSTACK_SERVER (host:port of the server's registration port) and VGSTACK_TOKEN (the join token on the server's Hosts page)")
	}
	var err error
	if out.Token, err = enroll.Parse(cfg.Token); err != nil {
		return out, fmt.Errorf("VGSTACK_TOKEN: %w", err)
	}
	address, ok := lis.Addr().(*net.TCPAddr)
	if !ok || address.Port < 1 || address.Port > math.MaxUint16 {
		return out, errors.New("VGSTACK_AGENT_LISTEN: not a TCP port")
	}
	out.ListenPort = int32(address.Port)
	return out, nil
}
