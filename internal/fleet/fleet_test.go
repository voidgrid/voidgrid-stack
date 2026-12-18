package fleet

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// engineLog records what the agent asked the fake Engine to do, besides reading.
type engineLog struct {
	mu    sync.Mutex
	calls []string
	// containers, if set, gives the body of the container list; images gives
	// the body of an image inspected by name or ID, and anything else is
	// not found.
	containers func() string
	images     map[string]string
	// routes gives the body of other reads, by path.
	routes map[string]string
}

func (l *engineLog) route(path string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	body, ok := l.routes[path]
	return body, ok
}

// frame is a piece of what the Engine sends for the logs of a container with no
// terminal: a header with the stream and the length, then the text.
func frame(stream byte, text string) string {
	n := len(text)
	return string([]byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + text //nolint:gosec // short test text
}

func (l *engineLog) image(name string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	body, ok := l.images[name]
	return body, ok
}

func (l *engineLog) listing() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.containers != nil {
		return l.containers()
	}
	return ""
}

func (l *engineLog) add(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *engineLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

type rig struct {
	engine   *engineLog
	t        *testing.T
	agentDir func() string // the agent's data directory
	db       *store.Store
	fleet    *Fleet
	reg      *registry.Registry
	agent    *agent.Agent
	host     store.Host

	compose   *fakeCompose
	ca        *pki.CA
	client    tls.Certificate
	stopFleet context.CancelFunc
}

// fakeDockerAt answers /version on a unix socket, as the Engine does, and lists one running container of the stack "web" made in workdir,
// from configuration whose hash is h-old.
func fakeDockerAt(t *testing.T, workdir string, calls *engineLog) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "d.sock")
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			calls.add(r.Method + " " + r.URL.Path)
			if strings.HasSuffix(r.URL.Path, "/tag") {
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if body, ok := calls.route(r.URL.Path); ok {
			_, _ = w.Write([]byte(body))
			return
		}
		if name, ok := strings.CutPrefix(r.URL.Path, "/images/"); ok {
			body, found := calls.image(strings.TrimSuffix(name, "/json"))
			if !found {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
			return
		}
		body := `{"Version":"29.0.0"}`
		if listed := calls.listing(); r.URL.Path == "/containers/json" && listed != "" {
			body = listed
		} else if r.URL.Path == "/containers/json" {
			body = `[{"Id":"abc123def4567890","Names":["/web-app-1"],"Image":"nginx","State":"running","Status":"Up 1 hour","Labels":{
				"com.docker.compose.project":"web","com.docker.compose.service":"app",
				"com.docker.compose.config-hash":"h-old","com.docker.compose.version":"5.8.1","com.docker.compose.project.working_dir":"` + workdir + `"}}]`
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	srv.Listener = lis
	srv.Start()
	t.Cleanup(srv.Close)
	return socket
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return lis
}

// newRig enrolls a real agent, serving, with a server's fleet.
func newRig(t *testing.T, stackDirs ...string) *rig {
	t.Helper()
	return newRigAt(t, "/srv/stacks/web", stackDirs...)
}

// newRigAt is newRig with the running stack's directory where the test says.
func newRigAt(t *testing.T, workdir string, stackDirs ...string) *rig {
	t.Helper()
	return newRigWith(t, workdir, nil, nil, stackDirs...)
}

// newRigWith is newRigAt with the Engine the test sets up and a say in how the
// agent is made.
func newRigWith(t *testing.T, workdir string, engine *engineLog, tune func(*agent.Host), stackDirs ...string) *rig {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	registryCert, err := pki.LoadOrCreateRegistryCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := ca.LoadOrCreateClientCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.New(db, registryCert, ca)
	registerLis := listen(t)
	served := make(chan error, 1)
	go func() { served <- reg.Serve(ctx, registerLis) }()

	if engine == nil {
		engine = &engineLog{}
	}
	agentData := t.TempDir()
	a, err := agent.Load(agentData)
	if err != nil {
		t.Fatal(err)
	}
	agentLis := listen(t)
	compose := &fakeCompose{}
	host := agent.Host{DockerSocket: fakeDockerAt(t, workdir, engine), StackDirs: stackDirs, Compose: compose}
	if tune != nil {
		tune(&host)
	}
	grpcServer := a.Server(host)
	var r *rig
	go func() {
		if err := grpcServer.Serve(agentLis); err != nil {
			t.Log(err)
		}
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		cancel()
		r.stopFleet()
		r.fleet.Wait()
		if err := <-served; err != nil {
			t.Error(err)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})

	text, err := reg.JoinToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	token, err := enroll.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	fleetCtx, stopFleet := context.WithCancel(ctx)
	r = &rig{t: t, engine: engine, agentDir: func() string { return agentData }, db: db, fleet: New(fleetCtx, db, ca, clientCert), reg: reg, agent: a, compose: compose, ca: ca, client: clientCert, stopFleet: stopFleet}
	enrolled := make(chan error, 1)
	go func() {
		enrolled <- a.Register(ctx, agent.RegisterConfig{Server: registerLis.Addr().String(), Token: token, ListenPort: 1, PollEvery: 20 * time.Millisecond})
	}()
	var waiting []store.Registration
	for deadline := time.Now().Add(5 * time.Second); len(waiting) == 0; time.Sleep(20 * time.Millisecond) {
		if waiting, err = db.Registrations(ctx); err != nil || time.Now().After(deadline) {
			t.Fatal("the agent did not register", err)
		}
	}
	if r.host, err = reg.Approve(ctx, waiting[0].ID, "alpha", agentLis.Addr().String(), ""); err != nil {
		t.Fatal(err)
	}
	if err := <-enrolled; err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) check() store.Host {
	r.t.Helper()
	r.fleet.CheckAll(context.Background())
	h, err := r.db.Host(context.Background(), r.host.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func TestAHostReportsWhatItCanReach(t *testing.T) {
	writable, readonly := t.TempDir(), filepath.Join(t.TempDir(), "readonly")
	if err := os.Mkdir(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, writable, readonly, "/no/such/dir")
	h := r.check()
	if !Online(h) {
		t.Fatalf("offline: %q", h.LastError)
	}
	info := InfoOf(h)
	if info.DockerVersion != "29.0.0" || len(info.StackDirs) != 3 {
		t.Fatalf("info = %+v", info)
	}
	if d := info.StackDirs[0]; !d.Readable || !d.Writable {
		t.Errorf("writable dir = %+v", d)
	}
	if d := info.StackDirs[1]; !d.Readable || (d.Writable && os.Getuid() != 0) {
		t.Errorf("read-only dir = %+v", d)
	}
	if info.StackDirs[2].Error == "" {
		t.Error("a missing directory has no error")
	}
}

func TestOnlyTheServerAndTheRecordedAgentAreAccepted(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if h := r.check(); !Online(h) {
		t.Fatalf("offline: %q", h.LastError)
	}

	// Another CA's "server" is refused by the agent.
	otherDir := t.TempDir()
	otherCA, err := pki.LoadOrCreateCA(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := otherCA.LoadOrCreateClientCert(otherDir)
	if err != nil {
		t.Fatal(err)
	}
	for name, certs := range map[string][]tls.Certificate{"a stranger's certificate": {stranger}, "no certificate": nil} {
		bad := New(context.Background(), r.db, r.fleet.ca, tls.Certificate{})
		var shown []byte
		if certs != nil {
			bad.client = certs[0]
		}
		conn, err := bad.dial(r.host, &shown)
		if err != nil {
			t.Fatal(err)
		}
		client := agentpb.NewAgentClient(conn)
		if _, err := client.Ping(ctx, &agentpb.PingRequest{}); err == nil {
			t.Errorf("%s was accepted", name)
		}
		// A streaming call is gated as well.
		if stream, err := client.WatchJob(ctx, &agentpb.WatchJobRequest{JobId: "x"}); err == nil {
			if _, err := stream.Recv(); err == nil || status.Code(err) == codes.NotFound {
				t.Errorf("%s was accepted on a streaming call: %v", name, err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// A certificate the CA signed but did not record for the host is refused,
	// as after the host was replaced.
	recorded := r.host.Certificate
	if err := r.db.FinishRenewal(ctx, r.host.ID, []byte("another")); err != nil {
		t.Fatal(err)
	}
	if h := r.check(); Online(h) || !strings.Contains(h.LastError, "not the one issued") {
		t.Errorf("an unrecorded certificate: online=%v %q", Online(h), h.LastError)
	}
	if err := r.db.FinishRenewal(ctx, r.host.ID, recorded); err != nil {
		t.Fatal(err)
	}
	if h := r.check(); !Online(h) {
		t.Errorf("recorded again: %q", h.LastError)
	}
}

func TestRenewal(t *testing.T) {
	r := newRig(t)
	r.fleet.renewBefore = 100 * 365 * 24 * time.Hour // everything is due
	before := r.host.Certificate
	h := r.check()
	if !Online(h) || bytes.Equal(h.Certificate, before) || h.NextCertificate != nil {
		t.Fatalf("not renewed: online=%v %q", Online(h), h.LastError)
	}
	r.fleet.renewBefore = pki.AgentRenewBefore
	if again := r.check(); !Online(again) || !bytes.Equal(again.Certificate, h.Certificate) {
		t.Fatalf("after renewal: %q", again.LastError)
	}
}

func TestStacksOfAHostAreKeptWhenItGoesAway(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	list, err := r.fleet.Stacks(ctx)
	if err != nil || len(list) != 1 || len(list[0].Stacks) != 1 {
		t.Fatalf("stacks = %+v, %v", list, err)
	}
	s := list[0].Stacks[0]
	if running, total := s.Running(); s.Project != "web" || running != 1 || total != 1 {
		t.Errorf("stack = %+v", s)
	}

	if err := r.db.EditHost(ctx, r.host.ID, "alpha", "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	r.fleet.ListAll(ctx)
	if list, err = r.fleet.Stacks(ctx); err != nil || list[0].Error == "" || len(list[0].Stacks) != 1 {
		t.Errorf("after losing the host = %+v, %v", list, err)
	}
}

// fakeCompose stands in for docker compose on the agent.
type fakeCompose struct {
	mu       sync.Mutex
	runs     [][]string
	profiles [][]string
	gate     chan struct{} // when set, a run waits for it to close
	exit     int
	hashed   []*docker.Replacement
	drift    bool // the files on disk give another hash than the container's
	defined  []string
	uses     map[string][]string
	version  string
	config   string // what Config returns, if set
}

func (f *fakeCompose) Config(context.Context, stacks.Query) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.config != "" {
		return []byte(f.config), nil
	}
	return []byte(`{"name":"web","services":{"app":{"image":"nginx"},"db":{"image":"postgres"}}}`), nil
}

// Hashes gives the hash the container was made from, unless the content put in
// place of a file says NEW, for another, or BROKEN, for a file compose rejects.
// A line "${UNSET}" in it is a variable that is not set.
func (f *fakeCompose) Hashes(_ context.Context, q stacks.Query, _ []string, rep *docker.Replacement) (stacks.Hashes, error) {
	f.mu.Lock()
	f.hashed = append(f.hashed, rep)
	drift := f.drift
	f.mu.Unlock()
	h := stacks.Hashes{ByService: map[string]string{"app": "h-old"}}
	if drift {
		h.ByService["app"] = "h-disk"
	}
	content := ""
	if rep != nil {
		content = string(rep.Content)
	} else if len(q.Files) > 0 {
		b, _ := os.ReadFile(q.Files[0]) // what is on disk, as compose would read it
		content = string(b)
	}
	switch {
	case strings.Contains(content, "BROKEN"):
		return stacks.Hashes{}, errors.New("yaml: line 3: could not find expected ':'")
	case strings.Contains(content, "NEW"):
		h.ByService["app"] = "h-new"
	}
	if strings.Contains(content, "${UNSET}") {
		h.Unset = []string{"UNSET"}
	}
	return h, nil
}

// Shape defines the services the test sets, "app" unless it says otherwise.
func (f *fakeCompose) Shape(context.Context, stacks.Query, *docker.Replacement) (stacks.Shape, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := []string{"app"}
	if f.defined != nil {
		names = f.defined
	}
	return stacks.Shape{Names: names, Uses: f.uses}, nil
}

func (f *fakeCompose) Version(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.version == "" {
		return "5.8.1", nil
	}
	return f.version, nil
}

func (f *fakeCompose) Run(ctx context.Context, _ stacks.Query, profiles, args []string, out io.Writer) (int, error) {
	f.mu.Lock()
	f.runs, f.profiles = append(f.runs, args), append(f.profiles, profiles)
	gate, exit := f.gate, f.exit
	f.mu.Unlock()
	if _, err := fmt.Fprintf(out, "running %s\n", strings.Join(args, " ")); err != nil {
		return -1, err
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	return exit, nil
}

func (f *fakeCompose) last() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[len(f.runs)-1], f.profiles[len(f.profiles)-1]
}

func (r *rig) request(action stacks.Action, service string) JobRequest {
	return JobRequest{HostID: r.host.ID, Project: "web", Dir: "/srv/stacks/web", Action: action, Service: service, Actor: "tester"}
}

// ended waits for a job to finish.
func (r *rig) ended(id string) store.Job {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		j, err := r.db.Job(context.Background(), id)
		if err != nil {
			r.t.Fatal(err)
		}
		if j.Status != store.JobRunning {
			return j
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the job did not end: %+v", j)
		}
	}
}

func TestAJobRunsOnTheAgentAndIsRecorded(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	if err := r.db.SetStackProfiles(ctx, r.host.ID, "/srv/stacks/web", "web", []string{"debug"}); err != nil {
		t.Fatal(err)
	}

	job, err := r.fleet.StartJob(ctx, r.request(stacks.ActionRestart, "app"))
	if err != nil {
		t.Fatal(err)
	}
	done := r.ended(job.ID)
	args, profiles := r.compose.last()
	if done.Status != store.JobSucceeded || strings.Join(args, " ") != "restart app" || strings.Join(profiles, ",") != "debug" {
		t.Errorf("job = %+v, args %v, profiles %v", done, args, profiles)
	}
	if _, output, _, err := r.fleet.Output(ctx, job.ID, 0); err != nil || output != "running restart app\n" {
		t.Errorf("output = %q, %v", output, err)
	}
	if _, output, next, _ := r.fleet.Output(ctx, job.ID, 8); output != "restart app\n" || next != 20 {
		t.Errorf("output from 8 = %q, next %d", output, next)
	}

	r.compose.exit = 3
	failed, err := r.fleet.StartJob(ctx, r.request(stacks.ActionRedeploy, ""))
	if err != nil {
		t.Fatal(err)
	}
	if j := r.ended(failed.ID); j.Status != store.JobFailed || j.ExitCode != 3 {
		t.Errorf("a failing job = %+v", j)
	}
	if args, _ := r.compose.last(); strings.Join(args, " ") != "up -d --force-recreate" {
		t.Errorf("redeploy ran %v", args)
	}
}

func TestOnlyWhatTheStackHasCanBeAskedFor(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	for name, req := range map[string]JobRequest{
		"a service that is not there": r.request(stacks.ActionStop, "nope"),
		"a flag for a service":        r.request(stacks.ActionStop, "--all"),
		"a service for down":          r.request(stacks.ActionDown, "app"),
		"an unknown action":           r.request("rm -rf", ""),
	} {
		if _, err := r.fleet.StartJob(ctx, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
		}
	}
	other := r.request(stacks.ActionUp, "")
	other.Dir = "/etc"
	if _, err := r.fleet.StartJob(ctx, other); !errors.Is(err, ErrNoStack) {
		t.Errorf("a directory outside the stacks = %v", err)
	}
	other = r.request(stacks.ActionUp, "")
	other.HostID = "nope"
	if _, err := r.fleet.StartJob(ctx, other); !errors.Is(err, ErrNoHost) {
		t.Errorf("an unknown host = %v", err)
	}
	if len(r.compose.runs) != 0 {
		t.Errorf("compose ran: %v", r.compose.runs)
	}
}

func TestOneJobAtATimePerStack(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.compose.gate = make(chan struct{})
	first, err := r.fleet.StartJob(ctx, r.request(stacks.ActionUp, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fleet.StartJob(ctx, r.request(stacks.ActionStop, "")); !errors.Is(err, ErrBusy) {
		t.Errorf("a second job = %v", err)
	}

	// Its output can be read while it runs.
	var live string
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(live, "running up -d"); time.Sleep(20 * time.Millisecond) {
		if _, live, _, err = r.fleet.Output(ctx, first.ID, 0); err != nil || time.Now().After(deadline) {
			t.Fatalf("live output = %q, %v", live, err)
		}
	}
	close(r.compose.gate)
	if j := r.ended(first.ID); j.Status != store.JobSucceeded {
		t.Errorf("job = %+v", j)
	}
}

func TestAJobSurvivesTheServerRestarting(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.compose.gate = make(chan struct{})
	job, err := r.fleet.StartJob(ctx, r.request(stacks.ActionPull, ""))
	if err != nil {
		t.Fatal(err)
	}
	r.stopFleet() // the server goes away mid-job
	r.fleet.Wait()
	if j, err := r.db.Job(ctx, job.ID); err != nil || j.Status != store.JobRunning {
		t.Fatalf("after stopping: %+v, %v", j, err)
	}

	close(r.compose.gate) // the agent finishes it meanwhile
	restarted, stop := context.WithCancel(ctx)
	defer stop()
	r.fleet = New(restarted, r.db, r.ca, r.client)
	r.stopFleet = stop
	r.fleet.resume(restarted)
	done := r.ended(job.ID)
	if _, output, _, _ := r.fleet.Output(ctx, job.ID, 0); done.Status != store.JobSucceeded || output != "running pull\n" {
		t.Errorf("after the restart: %+v, output %q", done, output)
	}

	// A job its agent has forgotten is written off, not followed forever.
	lost := store.Job{ID: "lost1", HostID: r.host.ID, HostName: "alpha", Project: "web", Dir: "/srv/stacks/web", Action: "up", Actor: "t", AgentJob: "unknown"}
	if err := r.db.AddJob(ctx, lost); err != nil {
		t.Fatal(err)
	}
	r.fleet.resume(restarted)
	if j := r.ended("lost1"); j.Status != store.JobLost || j.Error == "" {
		t.Errorf("a forgotten job = %+v", j)
	}
}
