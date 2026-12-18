package docker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func engine(t *testing.T, routes map[string]string) *Client {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "d.sock")
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/containers/abc123def456/logs" && r.URL.Query().Get("timestamps") != "1" {
			http.Error(w, "no timestamps", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	srv.Listener = lis
	srv.Start()
	t.Cleanup(srv.Close)
	return New(socket)
}

func frame(stream byte, text string) string {
	n := len(text)
	return string([]byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + text //nolint:gosec // short test text
}

func TestContainerLogsJoinsTheStreamsAndKeepsTheEnd(t *testing.T) {
	c := engine(t, map[string]string{
		"/containers/abc123def456/json": `{"Config":{"Tty":false},"HostConfig":{"LogConfig":{"Type":"json-file"}}}`,
		"/containers/abc123def456/logs": frame(1, "one\ntwo\n") + frame(2, "three\n") + frame(1, "four\n"),
	})
	got, err := c.ContainerLogs(context.Background(), "abc123def456", 100, 1<<20)
	if err != nil || string(got) != "one\ntwo\nthree\nfour\n" {
		t.Errorf("logs = %q, %v", got, err)
	}
	got, err = c.ContainerLogs(context.Background(), "abc123def456", 100, 10)
	if err != nil || !strings.HasSuffix(string(got), "four\n") || len(got) > 10 {
		t.Errorf("the end of the logs = %q, %v", got, err)
	}
}

func TestContainerLogsOfATerminalAreNotFramed(t *testing.T) {
	c := engine(t, map[string]string{
		"/containers/abc123def456/json": `{"Config":{"Tty":true},"HostConfig":{"LogConfig":{"Type":"local"}}}`,
		"/containers/abc123def456/logs": "plain\n",
	})
	if got, err := c.ContainerLogs(context.Background(), "abc123def456", 10, 100); err != nil || string(got) != "plain\n" {
		t.Errorf("logs = %q, %v", got, err)
	}
}

func TestContainerLogsOfADriverWithNoLogsAndOfABadID(t *testing.T) {
	c := engine(t, map[string]string{
		"/containers/abc123def456/json": `{"Config":{},"HostConfig":{"LogConfig":{"Type":"none"}}}`,
	})
	if _, err := c.ContainerLogs(context.Background(), "abc123def456", 10, 100); !errors.Is(err, ErrNoLogs) {
		t.Errorf("none = %v", err)
	}
	for _, id := range []string{"", "../x", "ABC", "abc123def456/../x"} {
		if _, err := c.ContainerLogs(context.Background(), id, 10, 100); err == nil {
			t.Errorf("%q was accepted", id)
		}
	}
}
