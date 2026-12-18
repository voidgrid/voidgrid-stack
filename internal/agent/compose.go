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
	// Hashes returns the hash of each service's configuration for the profiles,
	// as the files would give it with rep in place of one of them, if given.
	Hashes(ctx context.Context, q stacks.Query, profiles []string, rep *docker.Replacement) (stacks.Hashes, error)
	// Shape reads which services the files define, with every profile on, and
	// which share another's namespaces, as the files would be with rep in place
	// of one of them, if given.
	Shape(ctx context.Context, q stacks.Query, rep *docker.Replacement) (stacks.Shape, error)
	// Version is this host's Compose.
	Version(ctx context.Context) (string, error)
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

func (d dockerCompose) Hashes(ctx context.Context, q stacks.Query, profiles []string, rep *docker.Replacement) (stacks.Hashes, error) {
	stdout, stderr, err := d.client.ComposeHashes(ctx, q.Dir, q.Project, q.Files, q.EnvFile, profiles, rep)
	if err != nil {
		return stacks.Hashes{}, err
	}
	return stacks.ParseHashes(stdout, stderr), nil
}

func (d dockerCompose) Shape(ctx context.Context, q stacks.Query, rep *docker.Replacement) (stacks.Shape, error) {
	raw, err := d.client.ComposeShape(ctx, q.Dir, q.Project, q.Files, q.EnvFile, rep)
	if err != nil {
		return stacks.Shape{}, err
	}
	return stacks.ParseShape(raw)
}

func (d dockerCompose) Version(ctx context.Context) (string, error) {
	return docker.ComposeVersion(ctx)
}
