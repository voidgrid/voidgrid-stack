package stacks

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
)

// Compose file names, in the order compose prefers them.
var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

const (
	labelProject = "com.docker.compose.project"
	labelService = "com.docker.compose.service"
	labelOneOff  = "com.docker.compose.oneoff"
	labelDir     = "com.docker.compose.project.working_dir"
	labelFiles   = "com.docker.compose.project.config_files"
	labelEnvFile = "com.docker.compose.project.environment_file"
	labelHash    = "com.docker.compose.config-hash"
	labelVersion = "com.docker.compose.version"
	labelSablier = "sablier.enable"
)

const (
	// How long a parse is reused while the files it names are unchanged. It is
	// not forever because a file can pull in others that are not watched.
	keepParsed = 5 * time.Minute
	keepFailed = 30 * time.Second
	parsers    = 4
)

// Query is one run of `docker compose config`.
type Query struct {
	Dir     string   // where to run it
	Project string   // empty for compose's own default
	Files   []string // empty for compose's own default
	EnvFile []string
}

// ConfigFunc runs `docker compose config` and returns its JSON.
type ConfigFunc func(context.Context, Query) ([]byte, error)

// Finder lists the stacks in the stack directories.
type Finder struct {
	dirs   []string
	config ConfigFunc

	mu     sync.Mutex
	parsed map[string]parsed
}

type parsed struct {
	name     string
	services []Service
	err      string
	until    time.Time
	// raw is what compose printed. It holds resolved environment values: it
	// stays in the agent's memory, and only rules are checked against it.
	raw []byte
}

// NewFinder returns a Finder for the stack directories.
func NewFinder(dirs []string, config ConfigFunc) *Finder {
	clean := make([]string, len(dirs))
	for i, d := range dirs {
		clean[i] = filepath.Clean(d)
	}
	return &Finder{dirs: clean, config: config, parsed: map[string]parsed{}}
}

// project is what the containers of one compose project say about it.
type project struct {
	name, dir  string
	files, env []string
	containers map[string][]Container // by service
}

// List returns every stack in the stack directories: those with containers, and
// the down ones found on disk. Containers from elsewhere are left out.
func (f *Finder) List(ctx context.Context, containers []docker.Container) []Stack {
	projects := f.projects(containers)
	var queries []Query
	used := map[string]bool{}
	for _, p := range projects {
		used[p.dir] = true
		queries = append(queries, Query{Dir: p.dir, Project: p.name, Files: p.files, EnvFile: p.env})
	}
	for _, dir := range f.onDisk() {
		if !used[dir] {
			queries = append(queries, Query{Dir: dir})
		}
	}

	out := make([]Stack, len(queries))
	var wg sync.WaitGroup
	slots := make(chan struct{}, parsers)
	for i, q := range queries {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			result := f.parse(ctx, q)
			var running map[string][]Container
			if i < len(projects) {
				running = projects[i].containers
			}
			out[i] = assemble(q, result, running)
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b Stack) int { return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Dir, b.Dir)) })
	return out
}

// Find returns the stack the server names by project and directory, if it is
// there now.
func (f *Finder) Find(ctx context.Context, containers []docker.Container, project, dir string) (Stack, bool) {
	for _, s := range f.List(ctx, containers) {
		if s.Project == project && s.Dir == dir {
			return s, true
		}
	}
	return Stack{}, false
}

func (f *Finder) inside(path string) bool {
	return slices.ContainsFunc(f.dirs, func(d string) bool { return path == d || strings.HasPrefix(path, d+"/") })
}

// projects groups the containers of the projects that live in the stack
// directories.
func (f *Finder) projects(containers []docker.Container) []*project {
	byKey := map[string]*project{}
	var out []*project
	for _, c := range containers {
		name, service := c.Labels[labelProject], c.Labels[labelService]
		if name == "" || service == "" || strings.EqualFold(c.Labels[labelOneOff], "true") {
			continue
		}
		files := list(c.Labels[labelFiles])
		dir := filepath.Clean(c.Labels[labelDir])
		if !f.inside(dir) {
			i := slices.IndexFunc(files, f.inside)
			if i < 0 {
				continue
			}
			dir = filepath.Dir(files[i])
		}
		key := name + "\x00" + dir
		p := byKey[key]
		if p == nil {
			p = &project{name: name, dir: dir, files: files, env: list(c.Labels[labelEnvFile]), containers: map[string][]Container{}}
			byKey[key] = p
			out = append(out, p)
		}
		p.containers[service] = append(p.containers[service], container(c))
	}
	return out
}

// list splits a comma-separated label.
func list(label string) []string {
	if label == "" {
		return nil
	}
	return strings.Split(label, ",")
}

func container(c docker.Container) Container {
	out := Container{ID: c.ID, Image: c.Image, ImageID: c.ImageID, State: c.State, Status: c.Status, ConfigHash: c.Labels[labelHash], ComposeVersion: c.Labels[labelVersion]}
	if len(c.Names) > 0 {
		out.Name = strings.TrimPrefix(c.Names[0], "/")
	}
	switch {
	case strings.HasSuffix(c.Status, "(healthy)"):
		out.Health = "healthy"
	case strings.HasSuffix(c.Status, "(unhealthy)"):
		out.Health = "unhealthy"
	case strings.HasSuffix(c.Status, "(health: starting)"):
		out.Health = "starting"
	}
	// "Exited (137) 2 hours ago"
	if rest, ok := strings.CutPrefix(c.Status, "Exited ("); ok {
		code, _, _ := strings.Cut(rest, ")")
		if n, err := strconv.Atoi(code); err == nil {
			out.ExitCode = n
		}
	}
	out.Idle = c.State == "exited" && strings.EqualFold(c.Labels[labelSablier], "true")
	return out
}

// onDisk returns each stack directory and immediate subfolder holding a compose
// file. A directory that cannot be read shows on the Hosts page.
func (f *Finder) onDisk() []string {
	var out []string
	add := func(dir string) {
		for _, name := range composeFiles {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
				out = append(out, dir)
				return
			}
		}
	}
	for _, root := range f.dirs {
		add(root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				add(filepath.Join(root, e.Name()))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// key changes when the query, or a file it is known to read, changes.
func key(q Query) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q %q %q %q", q.Dir, q.Project, q.Files, q.EnvFile)
	watched := slices.Concat(q.Files, q.EnvFile)
	for _, name := range append([]string{".env", "compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}, composeFiles...) {
		watched = append(watched, filepath.Join(q.Dir, name))
	}
	for _, path := range watched {
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, " %q:%d:%d", path, info.ModTime().UnixNano(), info.Size())
		}
	}
	return b.String()
}

func (f *Finder) parse(ctx context.Context, q Query) parsed {
	k := key(q)
	f.mu.Lock()
	old, ok := f.parsed[k]
	f.mu.Unlock()
	if ok && time.Now().Before(old.until) {
		return old
	}
	result := f.run(ctx, q)
	if ctx.Err() == nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		for k, v := range f.parsed {
			if time.Now().After(v.until) {
				delete(f.parsed, k)
			}
		}
		f.parsed[k] = result
	}
	return result
}

// run keeps names from what compose prints, and the whole of it only here: the
// rest holds resolved environment values, which stay on the host.
func (f *Finder) run(ctx context.Context, q Query) parsed {
	failed := func(err error) parsed {
		msg := []rune(err.Error())
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return parsed{err: string(msg), until: time.Now().Add(keepFailed)}
	}
	raw, err := f.config(ctx, q)
	if err != nil {
		return failed(err)
	}
	var out struct {
		Name     string
		Services map[string]struct {
			Image    string
			Profiles []string
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return failed(fmt.Errorf("compose printed something unreadable: %w", err))
	}
	result := parsed{name: out.Name, until: time.Now().Add(keepParsed), raw: raw}
	for name, s := range out.Services {
		result.services = append(result.services, Service{Name: name, Image: s.Image, Profiles: s.Profiles})
	}
	return result
}

// assemble puts what the files say together with what Docker says.
func assemble(q Query, p parsed, running map[string][]Container) Stack {
	s := Stack{Project: cmp.Or(q.Project, p.name, filepath.Base(q.Dir)), Dir: q.Dir, Files: q.Files, Error: p.err, Service: []Service{}, query: q, config: p.raw}
	inFiles := map[string]bool{}
	for _, svc := range p.services {
		inFiles[svc.Name] = true
		svc.Containers = append([]Container{}, running[svc.Name]...)
		s.Service = append(s.Service, svc)
	}
	for name, containers := range running {
		if !inFiles[name] {
			// With a parse error nothing is known about the files.
			s.Service = append(s.Service, Service{Name: name, Orphan: p.err == "", Containers: containers})
		}
	}
	for _, svc := range s.Service {
		slices.SortFunc(svc.Containers, func(a, b Container) int { return cmp.Compare(a.Name, b.Name) })
	}
	slices.SortFunc(s.Service, func(a, b Service) int { return cmp.Compare(a.Name, b.Name) })
	return s
}
