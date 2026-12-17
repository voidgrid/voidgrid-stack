package stacks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
)

func compose(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func run(project, service, dir, state, status string, labels ...string) docker.Container {
	l := map[string]string{labelProject: project, labelService: service, labelDir: dir, labelFiles: dir + "/compose.yaml"}
	for i := 0; i+1 < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	return docker.Container{Names: []string{"/" + project + "-" + service + "-1"}, Image: "img", State: state, Status: status, Labels: l}
}

func TestList(t *testing.T) {
	root := t.TempDir()
	web, off, broken := compose(t, root, "web"), compose(t, root, "off"), compose(t, root, "broken")
	compose(t, root, ".hidden")
	compose(t, root, "too/deep")

	var queries atomic.Int32
	finder := NewFinder([]string{root + "/"}, func(_ context.Context, q Query) ([]byte, error) {
		queries.Add(1)
		switch q.Dir {
		case broken:
			return nil, errors.New("yaml: line 1: did not find expected key")
		case web:
			return []byte(`{"name":"web","services":{"app":{"image":"nginx","environment":{"PASSWORD":"hunter2"}},
				"job":{"image":"busybox"},"debug":{"image":"busybox","profiles":["debug"]}}}`), nil
		default:
			return []byte(`{"name":"off","services":{"app":{"image":"redis"}}}`), nil
		}
	})
	containers := []docker.Container{
		run("web", "app", web, "running", "Up 2 hours (healthy)"),
		run("web", "job", web, "exited", "Exited (0) 2 hours ago"),
		run("web", "old", web, "running", "Up 2 hours"),
		run("elsewhere", "app", "/srv/other", "running", "Up 1 hour"),
		run("web", "app", web, "exited", "Exited (1) 1 hour ago", labelOneOff, "True"),
	}
	list := finder.List(context.Background(), containers)

	names := []string{}
	for _, s := range list {
		names = append(names, s.Project+":"+s.State())
	}
	if got := strings.Join(names, " "); got != "broken:down off:down web:running" {
		t.Fatalf("stacks = %s", got)
	}
	if list[0].Error == "" || list[1].Dir != off {
		t.Errorf("broken = %+v, off = %+v", list[0], list[1])
	}
	services := map[string]Service{}
	for _, s := range list[2].Service {
		services[s.Name] = s
	}
	if len(services) != 4 || !services["old"].Orphan || len(services["debug"].Containers) != 0 {
		t.Errorf("web services = %+v", services)
	}
	if c := services["app"].Containers; len(c) != 1 || c[0].Health != "healthy" || c[0].Name != "web-app-1" {
		t.Errorf("app containers = %+v", c)
	}
	if !list[2].Matches("NGINX") || list[2].Matches("redis") {
		t.Error("search")
	}

	before := queries.Load()
	finder.List(context.Background(), containers)
	if queries.Load() != before {
		t.Errorf("unchanged files were parsed again")
	}
	if err := os.WriteFile(filepath.Join(off, ".env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	finder.List(context.Background(), containers)
	if queries.Load() != before+1 {
		t.Errorf("after a change: %d parses, want 1", queries.Load()-before)
	}
}

func TestState(t *testing.T) {
	c := func(state, status string, labels ...string) Container {
		return container(run("p", "s", "/d", state, status, labels...))
	}
	up, unhealthy := c("running", "Up 1m"), c("running", "Up 1m (unhealthy)")
	done, crashed := c("exited", "Exited (0) 1m ago"), c("exited", "Exited (137) 1m ago")
	idle := c("exited", "Exited (143) 1m ago", labelSablier, "true")
	one := func(cs ...Container) Stack {
		s := Stack{}
		for _, c := range cs {
			s.Service = append(s.Service, Service{Containers: []Container{c}})
		}
		return s
	}
	for name, test := range map[string]struct {
		stack Stack
		want  string
	}{
		"all up":             {one(up, up), StateRunning},
		"a finished job":     {one(up, done), StateRunning},
		"a crash":            {one(up, crashed), StatePartial},
		"unhealthy":          {one(up, unhealthy), StatePartial},
		"sablier beside up":  {one(up, idle), StateRunning},
		"all sablier":        {one(idle, idle), StateIdle},
		"stopped":            {one(done, done), StateStopped},
		"no containers":      {Stack{Service: []Service{{}}}, StateDown},
		"a service not made": {Stack{Service: []Service{{Containers: []Container{up}}, {}}}, StatePartial},
	} {
		if got := test.stack.State(); got != test.want {
			t.Errorf("%s = %s, want %s", name, got, test.want)
		}
	}
	if idle.Condition() != "idle" || unhealthy.Condition() != "unhealthy" || crashed.ExitCode != 137 {
		t.Errorf("conditions: %s %s %d", idle.Condition(), unhealthy.Condition(), crashed.ExitCode)
	}
}
