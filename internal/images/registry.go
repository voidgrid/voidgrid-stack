package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxBody  = 4 << 20
	maxPages = 10
)

// manifestTypes are what a registry may answer to a request for a tag.
const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// Client asks registries, anonymously, for digests and tags.
type Client struct {
	// HTTP is the client to use; the default has a timeout.
	HTTP *http.Client

	mu     sync.Mutex
	tokens map[string]string // by registry and repository
}

// Errors from a registry.
var (
	ErrNotFound = errors.New("the registry has no such image or tag")
	ErrAuth     = errors.New("the registry wants credentials, which this version does not have")
)

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

// scheme is https, except for a registry on this host, which docker too talks to
// in plain http.
func scheme(host string) string {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return "http"
	}
	return "https"
}

// Digest returns the digest the registry has for the reference's tag.
func (c *Client) Digest(ctx context.Context, r Ref) (string, error) {
	if r.Tag == "" {
		return "", fmt.Errorf("%w: no tag", ErrRef)
	}
	u := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", scheme(r.Host()), r.Host(), r.Repo, r.Tag)
	res, err := c.get(ctx, r, http.MethodGet, u)
	if err != nil {
		return "", err
	}
	defer res.Body.Close() //nolint:errcheck // read only
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return "", err
	}
	if d := res.Header.Get("Docker-Content-Digest"); digestRe.MatchString(d) {
		return d, nil
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Tags lists the repository's tags.
func (c *Client) Tags(ctx context.Context, r Ref) ([]string, error) {
	next := fmt.Sprintf("%s://%s/v2/%s/tags/list?n=1000", scheme(r.Host()), r.Host(), r.Repo)
	var out []string
	for range maxPages {
		res, err := c.get(ctx, r, http.MethodGet, next)
		if err != nil {
			return out, err
		}
		var page struct{ Tags []string }
		err = json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(&page)
		link := res.Header.Get("Link")
		_ = res.Body.Close()
		if err != nil {
			return out, fmt.Errorf("read the registry's tags: %w", err)
		}
		out = append(out, page.Tags...)
		if next = nextLink(next, link); next == "" {
			break
		}
	}
	return out, nil
}

var linkNext = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

// nextLink resolves the Link header's next page against the page asked for. A
// page on another host is not followed.
func nextLink(current, header string) string {
	m := linkNext.FindStringSubmatch(header)
	if m == nil {
		return ""
	}
	base, err := url.Parse(current)
	if err != nil {
		return ""
	}
	u, err := base.Parse(m[1])
	if err != nil || u.Host != base.Host {
		return ""
	}
	return u.String()
}

// get makes the request, with a token if the registry asks for one. The
// caller closes the body.
func (c *Client) get(ctx context.Context, r Ref, method, u string) (*http.Response, error) {
	key := r.Host() + " " + r.Repo
	c.mu.Lock()
	token := c.tokens[key]
	c.mu.Unlock()
	for attempt := range 2 {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", manifestTypes)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := c.client().Do(req)
		if err != nil {
			return nil, fmt.Errorf("ask %s: %w", r.Host(), err)
		}
		switch {
		case res.StatusCode == http.StatusOK:
			return res, nil
		case res.StatusCode == http.StatusUnauthorized && attempt == 0:
			challenge := res.Header.Get("Www-Authenticate")
			_ = res.Body.Close()
			if token, err = c.fetchToken(ctx, r, challenge); err != nil {
				return nil, err
			}
			c.mu.Lock()
			if c.tokens == nil {
				c.tokens = map[string]string{}
			}
			c.tokens[key] = token
			c.mu.Unlock()
			continue
		}
		defer res.Body.Close() //nolint:errcheck // read only
		switch res.StatusCode {
		case http.StatusNotFound:
			return nil, ErrNotFound
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("%s answered %s", r.Host(), res.Status)
	}
	return nil, ErrAuth
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// fetchToken gets an anonymous token for the challenge a registry sent.
func (c *Client) fetchToken(ctx context.Context, r Ref, challenge string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", ErrAuth
	}
	params := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" || realm.Scheme != scheme(realm.Host) {
		return "", fmt.Errorf("%s sent a token address that is not https", r.Host())
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + r.Repo + ":pull"
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	res, err := c.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("get a token from %s: %w", realm.Host, err)
	}
	defer res.Body.Close() //nolint:errcheck // read only
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", ErrAuth
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s to a token request", realm.Host, res.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(&t); err != nil {
		return "", fmt.Errorf("read the token: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", ErrAuth
	}
	return t.Token, nil
}
