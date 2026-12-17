package registry_test

import (
	"context"
	"encoding/hex"
	"net"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/registry"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

type server struct {
	db      *store.Store
	reg     *registry.Registry
	address string
}

func start(t *testing.T) server {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := pki.LoadOrCreateRegistryCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.New(db, cert, ca)
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- reg.Serve(ctx, lis) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return server{db: db, reg: reg, address: lis.Addr().String()}
}

func (s server) token(t *testing.T) enroll.Token {
	t.Helper()
	text, err := s.reg.JoinToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	token, err := enroll.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (s server) waiting(t *testing.T) []store.Registration {
	t.Helper()
	list, err := s.db.Registrations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// register runs the agent's registration for long enough to register and poll.
func (s server) register(t *testing.T, a *agent.Agent, token enroll.Token) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	err := a.Register(ctx, agent.RegisterConfig{
		Server: s.address, Token: token, ListenPort: 8802, PollEvery: 20 * time.Millisecond,
	})
	if ctx.Err() == nil {
		t.Fatalf("registration stopped early: %v", err)
	}
}

func load(t *testing.T, dir string) *agent.Agent {
	t.Helper()
	a, err := agent.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAgentAppearsAsPending(t *testing.T) {
	s := start(t)
	dir := t.TempDir()
	a := load(t, dir)
	s.register(t, a, s.token(t))

	list := s.waiting(t)
	if len(list) != 1 {
		t.Fatalf("%d registrations, want 1", len(list))
	}
	if got := list[0]; got.Fingerprint != a.Fingerprint() || got.Status != store.RegistrationPending || got.Address != "127.0.0.1:8802" {
		t.Errorf("registration = %+v", got)
	}

	// The same agent after a restart is the same registration.
	s.register(t, load(t, dir), s.token(t))
	if again := s.waiting(t); len(again) != 1 || again[0].ID != list[0].ID {
		t.Errorf("after a restart: %d registrations", len(again))
	}
}

func TestWrongTokensAreRefused(t *testing.T) {
	s := start(t)
	good := s.token(t)

	wrongSecret := good
	wrongSecret.Secret = make([]byte, enroll.SecretLen)
	s.register(t, load(t, t.TempDir()), wrongSecret)

	// A token from another server: the agent must not even send its secret.
	s.register(t, load(t, t.TempDir()), start(t).token(t))

	if list := s.waiting(t); len(list) != 0 {
		t.Errorf("%d registrations from wrong tokens", len(list))
	}

	// Rotating the token drops those waiting and refuses the old one.
	s.register(t, load(t, t.TempDir()), good)
	if err := s.reg.RotateJoinToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.register(t, load(t, t.TempDir()), good)
	if list := s.waiting(t); len(list) != 0 {
		t.Errorf("%d registrations after rotating", len(list))
	}
	if hex.EncodeToString(s.token(t).Secret) == hex.EncodeToString(good.Secret) {
		t.Error("the secret did not change")
	}
}

func TestOnlyACappedNumberCanWait(t *testing.T) {
	s := start(t)
	for i := range 50 {
		if _, _, err := s.db.AddRegistration(context.Background(), store.Registration{
			ID: hex.EncodeToString([]byte{byte(i)}), Fingerprint: hex.EncodeToString([]byte{byte(i)}), Certificate: []byte{1},
		}); err != nil {
			t.Fatal(err)
		}
	}
	s.register(t, load(t, t.TempDir()), s.token(t))
	if got := len(s.waiting(t)); got != 50 {
		t.Errorf("%d registrations, want the cap of 50", got)
	}
}
