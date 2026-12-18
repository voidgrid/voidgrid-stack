package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// compose builds a docker compose command that runs in dir.
func (c *Client) compose(ctx context.Context, dir, project string, files, envFiles, profiles []string, args ...string) *exec.Cmd {
	all := []string{"compose", "--ansi", "never", "--progress", "plain"}
	for _, p := range profiles {
		all = append(all, "--profile", p)
	}
	if project != "" {
		all = append(all, "--project-name", project, "--project-directory", dir)
	}
	for _, f := range files {
		all = append(all, "--file", f)
	}
	for _, f := range envFiles {
		all = append(all, "--env-file", f)
	}
	cmd := exec.CommandContext(ctx, "docker", append(all, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "DOCKER_HOST=unix://" + c.socket}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// ComposeRun runs a compose command, sending what it prints to out, and returns
// its exit status. It runs as ComposeConfig does.
func (c *Client) ComposeRun(ctx context.Context, dir, project string, files, envFiles, profiles, args []string, out io.Writer) (int, error) {
	cmd := c.compose(ctx, dir, project, files, envFiles, profiles, args...)
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	default:
		return -1, fmt.Errorf("run docker compose: %w", err)
	}
}

// ComposeConfig runs `docker compose config` in dir and returns its JSON. An
// empty project, files or env files leave compose's own defaults.
//
// It gets none of the agent's environment: a variable there would override the
// stack's .env, and would put the agent's own settings within a stack's reach.
func (c *Client) ComposeConfig(ctx context.Context, dir, project string, files, envFiles []string) ([]byte, error) {
	cmd := c.compose(ctx, dir, project, files, envFiles, []string{"*"}, "config", "--format", "json")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("run docker compose config: %w", err)
	}
	return out, nil
}
