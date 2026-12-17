// Package docker is a small client for what the agent asks of Docker.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
)

// Client talks to the Docker Engine on its socket.
type Client struct {
	socket string
	http   *http.Client
}

// New returns a client for the socket at path.
func New(path string) *Client {
	return &Client{socket: path, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}}
}

// Version returns the Engine's version.
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct{ Version string }
	err := c.get(ctx, "/version", &out)
	return out.Version, err
}

func (c *Client) get(ctx context.Context, path string, out any) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("reach Docker on %s: %w", c.socket, err)
	}
	defer func() { err = errors.Join(err, res.Body.Close()) }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("docker answered %s", res.Status)
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// Container is what the Engine lists about a container.
type Container struct {
	Names  []string
	Image  string
	State  string
	Status string
	Labels map[string]string
}

// ComposeContainers lists the containers compose made, stopped ones included.
func (c *Client) ComposeContainers(ctx context.Context) (out []Container, err error) {
	query := url.Values{"all": {"1"}, "filters": {`{"label":["com.docker.compose.project"]}`}}
	err = c.get(ctx, "/containers/json?"+query.Encode(), &out)
	return out, err
}

// ComposeVersion returns the version of the Compose plugin.
func ComposeVersion(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "compose", "version", "--short").Output()
	if err != nil {
		return "", fmt.Errorf("run docker compose: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
