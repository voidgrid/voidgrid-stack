// Package docker is a small client for what the agent asks of Docker.
package docker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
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
	Mounts  []Mount
}

// Mount is something a container has mounted.
type Mount struct {
	Type   string
	Source string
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

// ErrNoLogs is a container whose logging driver keeps no logs.
var ErrNoLogs = errors.New("the container's logging driver keeps no logs")

// ContainerLogs returns the last lines of a container's logs, each with
// Docker's time, stdout and stderr together. Only the last maxBytes are kept,
// which may start in the middle of a line.
func (c *Client) ContainerLogs(ctx context.Context, id string, tail, maxBytes int) (out []byte, err error) {
	if !containerID.MatchString(id) {
		return nil, fmt.Errorf("not a container ID: %q", id)
	}
	var info struct {
		Config     struct{ Tty bool }
		HostConfig struct{ LogConfig struct{ Type string } }
	}
	if err := c.get(ctx, "/containers/"+id+"/json", &info); err != nil {
		return nil, err
	}
	if info.HostConfig.LogConfig.Type == "none" {
		return nil, ErrNoLogs
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "tail": {strconv.Itoa(tail)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+id+"/logs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach Docker on %s: %w", c.socket, err)
	}
	defer func() { err = errors.Join(err, res.Body.Close()) }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker answered %s", res.Status)
	}
	keep := &tailWriter{max: maxBytes}
	if info.Config.Tty {
		_, err = io.Copy(keep, res.Body)
	} else {
		err = demux(keep, res.Body)
	}
	return keep.buf, err
}

// demux copies the frames of Docker's multiplexed stream: an eight byte header
// (stream, three zeros, the length) and the data.
func demux(w io.Writer, r io.Reader) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
	}
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// LogConfig is how a container keeps its logs.
type LogConfig struct {
	Driver  string
	Options map[string]string
}

// ContainerLogConfig returns the logging a container was made with: its driver
// and the options Docker applied, whether they came from the container or from
// the host's default.
func (c *Client) ContainerLogConfig(ctx context.Context, id string) (LogConfig, error) {
	if !containerID.MatchString(id) {
		return LogConfig{}, fmt.Errorf("not a container ID: %q", id)
	}
	var info struct {
		HostConfig struct {
			LogConfig struct {
				Type   string
				Config map[string]string
			}
		}
	}
	if err := c.get(ctx, "/containers/"+id+"/json", &info); err != nil {
		return LogConfig{}, err
	}
	return LogConfig{Driver: info.HostConfig.LogConfig.Type, Options: info.HostConfig.LogConfig.Config}, nil
}
