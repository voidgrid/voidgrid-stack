package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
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

// The API's inputs are described by reflection, which skips the fields of an
// embedded struct of an unexported type: a request that named the host then
// reached the handler with none.
func TestEveryFileOperationTakesItsParameters(t *testing.T) {
	a := newApp(t)
	a.setup()
	res := a.get("/api/v1/openapi.json")
	if res.status != http.StatusOK {
		t.Fatalf("openapi = %d", res.status)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters  []struct{ Name string }
			RequestBody struct {
				Content map[string]struct {
					Schema struct {
						Ref string `json:"$ref"`
					}
				}
			}
		}
		Components struct {
			Schemas map[string]struct{ Properties map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal([]byte(res.body), &doc); err != nil {
		t.Fatal(err)
	}
	has := func(names []string, want ...string) bool {
		for _, w := range want {
			if !slices.Contains(names, w) {
				return false
			}
		}
		return true
	}
	for _, c := range []struct{ path, method string }{{"/api/v1/stack-files", "get"}, {"/api/v1/stack-file", "get"}, {"/api/v1/stack-file/backups", "get"}, {"/api/v1/stack-file/backup", "get"}, {"/api/v1/stack-updates", "get"}, {"/api/v1/log-snapshots", "get"}, {"/api/v1/waivers", "get"}, {"/api/v1/log-snapshot", "get"}, {"/api/v1/logs", "get"}} {
		var names []string
		for _, p := range doc.Paths[c.path][c.method].Parameters {
			names = append(names, p.Name)
		}
		if !has(names, "host", "project", "dir") {
			t.Errorf("%s %s takes %v", c.method, c.path, names)
		}
	}
	for _, c := range []struct {
		path, method string
		want         []string
	}{
		{"/api/v1/stack-file/preview", "post", []string{"host", "project", "dir", "file", "content"}},
		{"/api/v1/stack-file", "put", []string{"host", "project", "dir", "file", "content", "base_hash", "apply", "plan", "confirmed"}},
		{"/api/v1/stack-apply", "post", []string{"host", "project", "dir", "plan", "confirmed"}},
		{"/api/v1/stack-update", "post", []string{"host", "project", "dir", "service", "plan", "use_tag", "confirmed"}},
		{"/api/v1/stack-rollback", "post", []string{"host", "project", "dir", "service"}},
		{"/api/v1/waivers", "post", []string{"host", "project", "dir", "rule", "service", "reason", "expires_at"}},
		{"/api/v1/rules/{id}", "put", []string{"title", "scope", "check", "message", "enabled"}},
	} {
		ref := doc.Paths[c.path][c.method].RequestBody.Content["application/json"].Schema.Ref
		var names []string
		for name := range doc.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")].Properties {
			names = append(names, name)
		}
		if !has(names, c.want...) {
			t.Errorf("%s %s takes %v, want %v", c.method, c.path, names, c.want)
		}
	}
}

func TestFileOperationsAskForTheScopesThatMatter(t *testing.T) {
	a := newApp(t)
	a.setup()
	token := func(scopes ...string) string {
		secret, _, err := a.service.NewToken(context.Background(), strings.Join(scopes, "-"), scopes)
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	read, write, exec := token("read"), token("read", "write"), token("read", "write", "exec")
	call := func(secret, method, path, body string) int {
		return a.do(newBrowser(t), method, path, strings.NewReader(body),
			"Authorization", "Bearer "+secret, "Content-Type", "application/json").status
	}
	const q = "?host=nope&project=p&dir=/d&file=.env"
	save := `{"host":"nope","project":"p","dir":"/d","file":".env","content":"A=1","base_hash":"h"}`
	preview := `{"host":"nope","project":"p","dir":"/d","file":".env","content":"A=1"}`
	for _, c := range []struct {
		name, secret, method, path, body string
		want                             int
	}{
		{"list with read", read, "GET", "/api/v1/stack-files" + q, "", 404},
		{"read a file with read", read, "GET", "/api/v1/stack-file" + q, "", 403},
		{"read a file with write", write, "GET", "/api/v1/stack-file" + q, "", 404},
		{"available with read", read, "GET", "/api/v1/updates", "", 200},
		{"batches with read", read, "GET", "/api/v1/update-batches", "", 200},
		{"no such batch", read, "GET", "/api/v1/update-batches/nope", "", 404},
		{"batch with read", read, "POST", "/api/v1/update-batches", `{"stacks":[{"host":"nope","project":"p","dir":"/d"}]}`, 403},
		{"batch with write", write, "POST", "/api/v1/update-batches", `{"stacks":[{"host":"nope","project":"p","dir":"/d"}]}`, 403},
		{"batch with exec", exec, "POST", "/api/v1/update-batches", `{"stacks":[{"host":"nope","project":"p","dir":"/d"}]}`, 422},
		{"ingress with read", read, "PUT", "/api/v1/stack-ingress", `{"host":"nope","project":"p","dir":"/d","ingress":true}`, 403},
		{"ingress with write", write, "PUT", "/api/v1/stack-ingress", `{"host":"nope","project":"p","dir":"/d","ingress":true}`, 404},
		{"copies with read", read, "GET", "/api/v1/stack-file/backups" + q, "", 403},
		{"copies with write", write, "GET", "/api/v1/stack-file/backups" + q, "", 404},
		{"a copy with read", read, "GET", "/api/v1/stack-file/backup" + q + "&id=x", "", 403},
		{"a copy with write", write, "GET", "/api/v1/stack-file/backup" + q + "&id=x", "", 404},
		{"preview with read", read, "POST", "/api/v1/stack-file/preview", preview, 403},
		{"preview with write", write, "POST", "/api/v1/stack-file/preview", preview, 404},
		{"save with write", write, "PUT", "/api/v1/stack-file", save, 403},
		{"save with exec", exec, "PUT", "/api/v1/stack-file", save, 404},
		{"apply with write", write, "POST", "/api/v1/stack-apply", `{"host":"nope","project":"p","dir":"/d","plan":"x"}`, 403},
		{"apply with exec", exec, "POST", "/api/v1/stack-apply", `{"host":"nope","project":"p","dir":"/d","plan":"x"}`, 404},
		{"kept logs with read", read, "GET", "/api/v1/log-snapshots?host=nope&project=p&dir=/d", "", 404},
		{"read kept logs with read", read, "GET", "/api/v1/log-snapshot?host=nope&project=p&dir=/d&id=x", "", 404},
		{"rules with read", read, "GET", "/api/v1/rules", "", 200},
		{"save a rule with read", read, "PUT", "/api/v1/rules/mine", `{"title":"t","scope":"stack","check":"true","message":"m","enabled":true}`, 403},
		{"save a rule with write", write, "PUT", "/api/v1/rules/mine", `{"title":"t","scope":"stack","check":"true","message":"m","enabled":true}`, 204},
		{"save a rule that does not compile", write, "PUT", "/api/v1/rules/bad", `{"title":"t","scope":"stack","check":"config.","message":"m","enabled":true}`, 422},
		{"save a rule that is not boolean", write, "PUT", "/api/v1/rules/bad", `{"title":"t","scope":"stack","check":"1 + 1","message":"m","enabled":true}`, 422},
		{"delete a rule with read", read, "DELETE", "/api/v1/rules/mine", "", 403},
		{"delete a rule with write", write, "DELETE", "/api/v1/rules/mine", "", 204},
		{"delete a rule twice", write, "DELETE", "/api/v1/rules/mine", "", 404},
		{"restore with read", read, "POST", "/api/v1/rules-restore", "", 403},
		{"restore with write", write, "POST", "/api/v1/rules-restore", "", 204},
		{"waivers with read", read, "GET", "/api/v1/waivers?host=nope&project=p&dir=/d", "", 200},
		{"waive with read", read, "POST", "/api/v1/waivers", `{"host":"nope","project":"p","dir":"/d","rule":"no-ports","reason":"r"}`, 403},
		{"waive with write", write, "POST", "/api/v1/waivers", `{"host":"nope","project":"p","dir":"/d","rule":"no-ports","reason":"r"}`, 404},
		{"unwaive with read", read, "DELETE", "/api/v1/waivers/x", "", 403},
		{"unwaive with write", write, "DELETE", "/api/v1/waivers/x", "", 404},
		{"check updates with read", read, "GET", "/api/v1/stack-updates?host=nope&project=p&dir=/d", "", 404},
		{"update with write", write, "POST", "/api/v1/stack-update", `{"host":"nope","project":"p","dir":"/d","service":"s","plan":"x"}`, 403},
		{"update with exec", exec, "POST", "/api/v1/stack-update", `{"host":"nope","project":"p","dir":"/d","service":"s","plan":"x"}`, 404},
		{"rollback with write", write, "POST", "/api/v1/stack-rollback", `{"host":"nope","project":"p","dir":"/d","service":"s"}`, 403},
		{"rollback with exec", exec, "POST", "/api/v1/stack-rollback", `{"host":"nope","project":"p","dir":"/d","service":"s"}`, 404},
	} {
		if got := call(c.secret, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s = %d, want %d", c.name, got, c.want)
		}
	}
}
