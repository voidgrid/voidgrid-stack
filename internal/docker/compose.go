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

// Replacement stands proposed content in for one file of a stack, so compose can
// be asked about a change before it is written. The stack's directory is
// untouched: a compose file goes in on standard input, an env file through a
// temporary file that is removed afterwards.
type Replacement struct {
	Path    string // the file as compose is told of it
	Content []byte
	Env     bool // an env file; otherwise a compose file
}

// apply puts the replacement into the files and env files compose is given. It
// returns what to give compose, what to send it on standard input, and a
// function that removes what was made.
func apply(rep *Replacement, files, envFiles []string) (outFiles, outEnv []string, stdin io.Reader, cleanup func() error, err error) {
	cleanup = func() error { return nil }
	if rep == nil {
		return files, envFiles, nil, cleanup, nil
	}
	if !rep.Env {
		return substitute(files, rep.Path, "-"), envFiles, bytes.NewReader(rep.Content), cleanup, nil
	}
	tmp, err := os.CreateTemp("", "vgst-env-*")
	if err != nil {
		return nil, nil, nil, cleanup, err
	}
	cleanup = func() error { return os.Remove(tmp.Name()) }
	if _, err := tmp.Write(rep.Content); err != nil {
		return nil, nil, nil, cleanup, errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return nil, nil, nil, cleanup, err
	}
	return files, substitute(envFiles, rep.Path, tmp.Name()), nil, cleanup, nil
}

// output runs a compose command with the replacement in place and returns what
// it printed and warned of. Its error is compose's own message.
func (c *Client) output(ctx context.Context, dir, project string, files, envFiles, profiles []string, rep *Replacement, args ...string) (stdout, stderr string, err error) {
	files, envFiles, stdin, cleanup, err := apply(rep, files, envFiles)
	defer func() { err = errors.Join(err, cleanup()) }()
	if err != nil {
		return "", "", err
	}
	cmd := c.compose(ctx, dir, project, files, envFiles, profiles, args...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, &errOut
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errOut.String()); msg != "" {
			return "", "", errors.New(msg)
		}
		return "", "", fmt.Errorf("run docker compose %s: %w", args[0], err)
	}
	return out.String(), errOut.String(), nil
}

// ComposeHashes runs `docker compose config --hash "*"` for the services the
// profiles select, and returns what it printed and what it warned of. The files
// must be given when a compose file is replaced: stdin stands for one of them,
// and compose would not look for the others.
func (c *Client) ComposeHashes(ctx context.Context, dir, project string, files, envFiles, profiles []string, rep *Replacement) (stdout, stderr string, err error) {
	return c.output(ctx, dir, project, files, envFiles, profiles, rep, "config", "--hash", "*")
}

// ComposeShape runs `docker compose config --format json` with every profile
// on, so that it names every service the files define, and returns the JSON.
func (c *Client) ComposeShape(ctx context.Context, dir, project string, files, envFiles []string, rep *Replacement) ([]byte, error) {
	stdout, _, err := c.output(ctx, dir, project, files, envFiles, []string{"*"}, rep, "config", "--format", "json")
	return []byte(stdout), err
}

// substitute replaces path in list, or adds it if it is not there.
func substitute(list []string, path, with string) []string {
	out := append([]string{}, list...)
	for i, p := range out {
		if p == path {
			out[i] = with
			return out
		}
	}
	return append(out, with)
}
