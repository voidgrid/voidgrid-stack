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
	"os"
	"os/signal"
	"strconv"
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

// runAgent registers with the server and waits.
func runAgent(ctx context.Context, cfg config.Agent) error {
	if cfg.Server == "" || cfg.Token == "" {
		return errors.New("set VGST_SERVER (host:port of the server's registration port) and VGST_TOKEN (the join token on the server's Hosts page)")
	}
	token, err := enroll.Parse(cfg.Token)
	if err != nil {
		return fmt.Errorf("VGST_TOKEN: %w", err)
	}
	_, portText, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return fmt.Errorf("VGST_AGENT_LISTEN: %w", err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("VGST_AGENT_LISTEN: %q is not a port", portText)
	}
	a, err := agent.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	slog.Info("agent started", "version", version.Version, "server", cfg.Server, "fingerprint", a.Fingerprint())
	err = a.Register(ctx, agent.RegisterConfig{Server: cfg.Server, Token: token, ListenPort: int32(port)})
	if ctx.Err() != nil {
		return nil // asked to stop
	}
	return err
}
