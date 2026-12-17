package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// ComposeConfig runs `docker compose config` in dir and returns its JSON. An
// empty project, files or env files leave compose's own defaults.
//
// It gets none of the agent's environment: a variable there would override the
// stack's .env, and would put the agent's own settings within a stack's reach.
func (c *Client) ComposeConfig(ctx context.Context, dir, project string, files, envFiles []string) ([]byte, error) {
	args := []string{"compose", "--profile", "*"}
	if project != "" {
		args = append(args, "--project-name", project, "--project-directory", dir)
	}
	for _, f := range files {
		args = append(args, "--file", f)
	}
	for _, f := range envFiles {
		args = append(args, "--env-file", f)
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, "config", "--format", "json")...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "DOCKER_HOST=unix://" + c.socket}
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
