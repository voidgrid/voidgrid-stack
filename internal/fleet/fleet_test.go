package fleet

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type rig struct {
	t     *testing.T
	db    *store.Store
	fleet *Fleet
	reg   *registry.Registry
	agent *agent.Agent
	host  store.Host
}

// fakeDocker answers /version on a unix socket, as the Engine does.
func fakeDocker(t *testing.T) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "d.sock")
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"Version":"29.0.0"}`
		if r.URL.Path == "/containers/json" {
			body = `[{"Names":["/web-app-1"],"Image":"nginx","State":"running","Status":"Up 1 hour","Labels":{
				"com.docker.compose.project":"web","com.docker.compose.service":"app",
				"com.docker.compose.project.working_dir":"/srv/stacks/web"}}]`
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

	a, err := agent.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agentLis := listen(t)
	grpcServer := a.Server(agent.Host{DockerSocket: fakeDocker(t), StackDirs: stackDirs})
	go func() {
		if err := grpcServer.Serve(agentLis); err != nil {
			t.Log(err)
		}
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		cancel()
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
	r := &rig{t: t, db: db, fleet: New(db, ca, clientCert), reg: reg, agent: a}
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
		bad := New(r.db, r.fleet.ca, tls.Certificate{})
		var shown []byte
		if certs != nil {
			bad.client = certs[0]
		}
		conn, err := bad.dial(r.host, &shown)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := agentpb.NewAgentClient(conn).Ping(ctx, &agentpb.PingRequest{}); err == nil {
			t.Errorf("%s was accepted", name)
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
