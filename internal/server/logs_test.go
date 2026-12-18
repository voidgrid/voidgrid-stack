package server

import (
	"context"
	"net/http"
	"testing"
)

func TestLogsNeedOnlyTheReadScopeAndRefuseBadRequests(t *testing.T) {
	a := newApp(t)
	a.setup()
	const q = "/api/v1/logs?host=nope&project=p&dir=/d"
	if res := a.do(newBrowser(t), http.MethodGet, q, nil); res.status != http.StatusUnauthorized {
		t.Errorf("signed out = %d, want 401", res.status)
	}
	read, _, err := a.service.NewToken(context.Background(), "read", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) response {
		return a.do(newBrowser(t), http.MethodGet, path, nil, "Authorization", "Bearer "+read)
	}
	if res := get(q); res.status != http.StatusNotFound {
		t.Errorf("a host that is not there = %d, want 404", res.status)
	}
	for name, path := range map[string]string{
		"a bad since":        q + "&since=yesterday",
		"a bad until":        q + "&until=soon",
		"follow with until":  q + "&follow=true&until=5m",
		"a tail that is big": q + "&tail=999999",
	} {
		if res := get(path); res.status != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d, want 422", name, res.status)
		}
	}
	if res := a.get("/stack/logs?host=nope&project=p&dir=/d"); res.status != http.StatusNotFound {
		t.Errorf("the page for a stack that is not there = %d, want 404", res.status)
	}
}
