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
	"regexp"
	"slices"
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
	ID    string `json:"Id"`
	Names []string
	Image string
	// ImageID is the image the container was made from, which a tag may
	// since have moved away from.
	ImageID string
	State   string
	Status  string
	Labels  map[string]string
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

// RemoveContainer stops a container and removes it. Its volumes stay: nothing
// asks the Engine to remove them.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	if !containerID.MatchString(id) {
		return fmt.Errorf("not a container ID: %q", id)
	}
	// 204 stopped it, 304 it was not running.
	if err := c.send(ctx, http.MethodPost, "/containers/"+id+"/stop?t=10", http.StatusNoContent, http.StatusNotModified); err != nil {
		return err
	}
	return c.send(ctx, http.MethodDelete, "/containers/"+id, http.StatusNoContent)
}

var containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

func (c *Client) send(ctx context.Context, method, path string, ok ...int) (err error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("reach Docker on %s: %w", c.socket, err)
	}
	defer func() { err = errors.Join(err, res.Body.Close()) }()
	if !slices.Contains(ok, res.StatusCode) {
		return fmt.Errorf("docker answered %s to %s", res.Status, method)
	}
	return nil
}

// Image is what the Engine knows of a local image.
type Image struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
}

// ErrNoImage is a reference the Engine has no image for.
var ErrNoImage = errors.New("no such image")

// Image inspects a local image, by ID or by reference.
func (c *Client) Image(ctx context.Context, ref string) (Image, error) {
	var out Image
	err := c.get(ctx, "/images/"+url.PathEscape(ref)+"/json", &out)
	if err != nil && strings.Contains(err.Error(), "404") {
		return out, ErrNoImage
	}
	return out, err
}

// TagImage makes repo:tag point at the image.
func (c *Client) TagImage(ctx context.Context, id, repo, tag string) error {
	q := url.Values{"repo": {repo}, "tag": {tag}}
	return c.send(ctx, http.MethodPost, "/images/"+url.PathEscape(id)+"/tag?"+q.Encode(), http.StatusCreated)
}
