// Command voidgrid-stack manages Docker Compose stacks. One binary runs as
// the server (UI, API, database) or as the agent on each Docker host.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/voidgrid/voidgrid-stack/internal/config"
	"github.com/voidgrid/voidgrid-stack/internal/server"
	"github.com/voidgrid/voidgrid-stack/internal/version"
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
		return server.Run(ctx, config.LoadServer(os.Getenv))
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
