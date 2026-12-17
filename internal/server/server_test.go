package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/config"
)

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestRoutes(t *testing.T) {
	h := handler(func(context.Context) error { return nil })
	for path, want := range map[string]struct {
		status int
		body   string
	}{
		"/healthz":             {http.StatusOK, ""},
		"/":                    {http.StatusOK, "voidgrid-stack"},
		"/static/terminal.css": {http.StatusOK, "--fg"},
		"/nope":                {http.StatusNotFound, ""},
	} {
		rec := get(h, path)
		if rec.Code != want.status || !strings.Contains(rec.Body.String(), want.body) {
			t.Errorf("GET %s = %d, body %q; want %d containing %q", path, rec.Code, rec.Body, want.status, want.body)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("GET %s: no Content-Security-Policy", path)
		}
	}
}

func TestHealthzReportsFailure(t *testing.T) {
	h := handler(func(context.Context) error { return errors.New("database gone") })
	if rec := get(h, "/healthz"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", rec.Code)
	}
}

func TestRunStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, handler(func(context.Context) error { return nil })) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Body.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestRunFailsWithoutADataDirectory(t *testing.T) {
	err := Run(context.Background(), config.Server{ListenAddr: "127.0.0.1:0", DataDir: "/dev/null/nope"})
	if err == nil {
		t.Fatal("want an error")
	}
}
