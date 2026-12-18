package agent

import (
	"context"
	"io"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// Compose is what the agent asks of docker compose.
type Compose interface {
	// Config returns `docker compose config` as JSON.
	Config(ctx context.Context, q stacks.Query) ([]byte, error)
	// Run runs compose with args, sending its output to out, and returns its exit status.
	Run(ctx context.Context, q stacks.Query, profiles, args []string, out io.Writer) (int, error)
}

type dockerCompose struct{ client *docker.Client }

func (d dockerCompose) Config(ctx context.Context, q stacks.Query) ([]byte, error) {
	return d.client.ComposeConfig(ctx, q.Dir, q.Project, q.Files, q.EnvFile)
}

func (d dockerCompose) Run(ctx context.Context, q stacks.Query, profiles, args []string, out io.Writer) (int, error) {
	return d.client.ComposeRun(ctx, q.Dir, q.Project, q.Files, q.EnvFile, profiles, args, out)
}
