package images

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]Ref{
		"nginx":                                 {"docker.io", "library/nginx", "latest", ""},
		"nginx:1.27":                            {"docker.io", "library/nginx", "1.27", ""},
		"grafana/grafana:11.2.0":                {"docker.io", "grafana/grafana", "11.2.0", ""},
		"ghcr.io/o/r:v1":                        {"ghcr.io", "o/r", "v1", ""},
		"registry:5000/r":                       {"registry:5000", "r", "latest", ""},
		"localhost/r:2":                         {"localhost", "r", "2", ""},
		"index.docker.io/library/redis:7":       {"docker.io", "library/redis", "7", ""},
		"a/b@sha256:" + strings.Repeat("a", 64): {"docker.io", "a/b", "", "sha256:" + strings.Repeat("a", 64)},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "Nginx", "a b", "a:", "a@sha256:x", "a/../b", "a:-x"} {
		if _, err := Parse(bad); !errors.Is(err, ErrRef) {
			t.Errorf("Parse(%q) = %v, want an error", bad, err)
		}
	}
}

func TestWithTag(t *testing.T) {
	for in, want := range map[string]string{"nginx:1.27": "nginx:1.28", "registry:5000/r:1.27": "registry:5000/r:1.28", "a/b:1.27-alpine": "a/b:1.28"} {
		got, err := WithTag(in, "1.28")
		if err != nil || got != want {
			t.Errorf("WithTag(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"nginx", "registry:5000/r", "a@sha256:" + strings.Repeat("a", 64)} {
		if _, err := WithTag(bad, "1"); err == nil {
			t.Errorf("WithTag(%q) did not fail", bad)
		}
	}
}

func TestNewerTag(t *testing.T) {
	tags := []string{"1.25", "1.26", "1.27", "1.27.1", "1.28-alpine", "2.0", "latest", "1.26-rc1", "v1.30", "1.9"}
	for _, c := range []struct {
		current, want string
		major         bool
	}{
		{"1.25", "2.0", true},
		{"1.27", "2.0", true},
		{"2.0", "", false},
		{"1.27.0", "1.27.1", false},
		{"1.27-alpine", "1.28-alpine", false},
		{"v1.2", "v1.30", false},
		{"latest", "", false},
		{"1.9", "2.0", true},
	} {
		got, major := NewerTag(c.current, tags)
		if got != c.want || major != c.major {
			t.Errorf("NewerTag(%q) = %q, %v; want %q, %v", c.current, got, major, c.want, c.major)
		}
	}
	if got, _ := NewerTag("1.2.3", []string{"1.2.4", "1.2.10", "1.3.0", "1.10.0"}); got != "1.10.0" {
		t.Errorf("numeric order: %q", got)
	}
}

// registry is a registry that asks for a token, as Docker Hub does.
func registry(t *testing.T, digest string, pages bool) (*httptest.Server, Ref) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:app:pull" || r.URL.Query().Get("service") != "reg" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"token":"tok"}`))
		case r.Header.Get("Authorization") != "Bearer tok":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/app/manifests/1.0":
			if !strings.Contains(r.Header.Get("Accept"), "image.index") {
				http.Error(w, "accept", http.StatusNotAcceptable)
				return
			}
			w.Header().Set("Docker-Content-Digest", digest)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/v2/app/manifests/gone":
			http.NotFound(w, r)
		case r.URL.Path == "/v2/app/tags/list" && pages && r.URL.Query().Get("last") == "":
			w.Header().Set("Link", `</v2/app/tags/list?n=1000&last=1.1>; rel="next"`)
			_, _ = w.Write([]byte(`{"tags":["1.0","1.1"]}`))
		case r.URL.Path == "/v2/app/tags/list":
			_, _ = w.Write([]byte(`{"tags":["1.2"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, Ref{Registry: strings.TrimPrefix(srv.URL, "http://"), Repo: "app", Tag: "1.0"}
}

func TestDigestAndTagsThroughATokenChallenge(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	_, ref := registry(t, digest, true)
	c := &Client{}
	if got, err := c.Digest(context.Background(), ref); err != nil || got != digest {
		t.Errorf("digest = %q, %v", got, err)
	}
	tags, err := c.Tags(context.Background(), ref)
	if err != nil || !slices.Equal(tags, []string{"1.0", "1.1", "1.2"}) {
		t.Errorf("tags = %v, %v", tags, err)
	}
	ref.Tag = "gone"
	if _, err := c.Digest(context.Background(), ref); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing tag = %v", err)
	}
}

func TestARegistryThatWantsCredentialsIsSaidSo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Www-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	ref := Ref{Registry: strings.TrimPrefix(srv.URL, "http://"), Repo: "app", Tag: "1"}
	if _, err := (&Client{}).Digest(context.Background(), ref); !errors.Is(err, ErrAuth) {
		t.Errorf("err = %v", err)
	}
}

func TestATokenAddressOnAnotherHostIsNotFollowedInPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Www-Authenticate", `Bearer realm="http://10.0.0.1/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	ref := Ref{Registry: strings.TrimPrefix(srv.URL, "http://"), Repo: "app", Tag: "1"}
	if _, err := (&Client{}).Digest(context.Background(), ref); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("err = %v", err)
	}
}

func TestNextLinkStaysOnTheHost(t *testing.T) {
	if got := nextLink("https://r/v2/a/tags/list?n=1", `</v2/a/tags/list?last=x>; rel="next"`); got != "https://r/v2/a/tags/list?last=x" {
		t.Errorf("got %q", got)
	}
	if got := nextLink("https://r/v2/a/tags/list", `<https://evil/x>; rel="next"`); got != "" {
		t.Errorf("followed %q", got)
	}
}
