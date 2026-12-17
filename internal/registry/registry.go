// Package registry is the server's side of enrollment: the join token and the
// registration port agents announce themselves on.
package registry

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	settingSecret = "join_secret"
	// maxUndecided caps registrations nobody has approved, so a leaked token
	// cannot fill the database.
	maxUndecided = 50
	// maxMessage is far more than a registration needs.
	maxMessage = 16 << 10
)

// Registry issues the join token and records who registers with it.
type Registry struct {
	agentpb.UnimplementedRegistryServer

	db   *store.Store
	cert tls.Certificate
	ca   *pki.CA

	mu       sync.Mutex // guards the secret, the cap and the refusal log
	refused  int
	lastWarn time.Time
}

// New returns a Registry whose port presents cert and whose approvals are
// signed by ca.
func New(db *store.Store, cert tls.Certificate, ca *pki.CA) *Registry {
	return &Registry{db: db, cert: cert, ca: ca}
}

func (r *Registry) secretLocked(ctx context.Context) ([]byte, error) {
	stored, err := r.db.Setting(ctx, settingSecret)
	if err != nil {
		return nil, err
	}
	if s, err := hex.DecodeString(stored); err == nil && len(s) == enroll.SecretLen {
		return s, nil
	}
	s, err := enroll.NewSecret()
	if err != nil {
		return nil, err
	}
	return s, r.db.SetSetting(ctx, settingSecret, hex.EncodeToString(s))
}

// JoinToken returns the token to give an agent.
func (r *Registry) JoinToken(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	secret, err := r.secretLocked(ctx)
	if err != nil {
		return "", err
	}
	return enroll.Format(secret, r.cert.Certificate[0]), nil
}

// RotateJoinToken replaces the secret and drops the registrations nobody
// approved. Enrolled agents are not affected: they use certificates.
func (r *Registry) RotateJoinToken(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	secret, err := enroll.NewSecret()
	if err != nil {
		return err
	}
	if err := r.db.SetSetting(ctx, settingSecret, hex.EncodeToString(secret)); err != nil {
		return err
	}
	return r.db.DeleteRegistrations(ctx)
}

// Serve runs the registration port on lis until ctx ends.
func (r *Registry) Serve(ctx context.Context, lis net.Listener) error {
	s := grpc.NewServer(grpc.MaxRecvMsgSize(maxMessage), grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{r.cert},
		// An agent's certificate is self-signed, so no CA can check it. The
		// handshake proves the agent holds its key, and a person's approval is
		// what grants anything.
		ClientAuth: tls.RequireAnyClientCert,
		NextProtos: []string{"h2"},
	})))
	agentpb.RegisterRegistryServer(s, r)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			s.Stop() // the calls are short and agents retry
		case <-stopped:
		}
	}()
	if err := s.Serve(lis); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func peerOf(ctx context.Context) (certificate []byte, host string, err error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, "", status.Error(codes.Unauthenticated, "no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return nil, "", status.Error(codes.Unauthenticated, "client certificate required")
	}
	host, _, err = net.SplitHostPort(p.Addr.String())
	if err != nil {
		return nil, "", status.Error(codes.Internal, "no peer address")
	}
	return info.State.PeerCertificates[0].Raw, host, nil
}

// refuseLocked logs wrong tokens at most once a minute.
func (r *Registry) refuseLocked(host string) {
	r.refused++
	if time.Since(r.lastWarn) < time.Minute {
		return
	}
	slog.Warn("refused a registration with a wrong join token", "from", host, "refused_since_last_warning", r.refused)
	r.refused, r.lastWarn = 0, time.Now()
}

// Register implements the Registry service.
func (r *Registry) Register(ctx context.Context, req *agentpb.RegisterRequest) (*agentpb.RegisterResponse, error) {
	cert, host, err := peerOf(ctx)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	secret, err := r.secretLocked(ctx)
	if err != nil {
		return nil, internal("load the join secret", err)
	}
	if subtle.ConstantTimeCompare(req.GetSecret(), secret) != 1 {
		r.refuseLocked(host)
		return nil, status.Error(codes.PermissionDenied, "wrong join token")
	}
	port := int(req.GetListenPort())
	if port < 1 || port > 65535 {
		return nil, status.Error(codes.InvalidArgument, "invalid listen port")
	}
	fingerprint := hex.EncodeToString(pki.Fingerprint(cert))
	if _, err := r.db.SeenRegistration(ctx, fingerprint); errors.Is(err, store.ErrNotFound) {
		list, err := r.db.Registrations(ctx)
		if err != nil {
			return nil, internal("list registrations", err)
		}
		if len(list) >= maxUndecided {
			return nil, status.Error(codes.ResourceExhausted, "too many registrations are waiting")
		}
	} else if err != nil {
		return nil, internal("look up the registration", err)
	}
	id, err := newID()
	if err != nil {
		return nil, internal("new ID", err)
	}
	reg, added, err := r.db.AddRegistration(ctx, store.Registration{
		ID: id, Fingerprint: fingerprint, Certificate: cert,
		Hostname: clean(req.GetHostname(), 100), Version: clean(req.GetVersion(), 50),
		Address: net.JoinHostPort(host, strconv.Itoa(port)),
	})
	if err != nil {
		return nil, internal("record the registration", err)
	}
	if added {
		slog.Info("an agent is waiting for approval", "hostname", reg.Hostname, "address", reg.Address, "fingerprint", fingerprint)
		event := store.Event{Actor: "agent", Action: "host.registered", Detail: reg.Hostname + " " + fingerprint, Source: host}
		if err := r.db.AddEvent(ctx, event); err != nil {
			slog.Error("audit", "action", event.Action, "err", err)
		}
	}
	return &agentpb.RegisterResponse{RegistrationId: reg.ID}, nil
}

// Poll implements the Registry service.
func (r *Registry) Poll(ctx context.Context, _ *agentpb.PollRequest) (*agentpb.PollResponse, error) {
	cert, _, err := peerOf(ctx)
	if err != nil {
		return nil, err
	}
	reg, err := r.db.SeenRegistration(ctx, hex.EncodeToString(pki.Fingerprint(cert)))
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "not registered")
	}
	if err != nil {
		return nil, internal("look up the registration", err)
	}
	switch reg.Status {
	case store.RegistrationRejected:
		return &agentpb.PollResponse{Status: agentpb.RegistrationStatus_REGISTRATION_STATUS_REJECTED}, nil
	case store.RegistrationApproved:
		return &agentpb.PollResponse{
			Status:  agentpb.RegistrationStatus_REGISTRATION_STATUS_APPROVED,
			AgentId: reg.HostID, CertDer: reg.Issued, CaDer: r.ca.Cert.Raw,
		}, nil
	}
	return &agentpb.PollResponse{Status: agentpb.RegistrationStatus_REGISTRATION_STATUS_PENDING}, nil
}

// internal keeps the details of a server fault out of what a caller is told.
func internal(what string, err error) error {
	slog.Error("registration: "+what, "err", err)
	return status.Error(codes.Internal, "internal error")
}

func newID() (string, error) {
	s, err := enroll.NewSecret()
	if err != nil {
		return "", fmt.Errorf("random ID: %w", err)
	}
	return hex.EncodeToString(s[:8]), nil
}

// clean makes what an agent says about itself safe to store and show.
func clean(s string, limit int) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || !unicode.IsPrint(c) {
			return -1
		}
		return c
	}, strings.TrimSpace(s))
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit])
	}
	return s
}

// ErrInput is a mistake in what was asked for, safe to show.
var ErrInput = errors.New("invalid")

// CheckHost tidies and validates what a person types for a host.
func CheckHost(name, address string) (string, string, error) {
	name, address = clean(name, 64), strings.TrimSpace(address)
	if name == "" {
		return "", "", fmt.Errorf("%w: a name is required", ErrInput)
	}
	host, port, err := net.SplitHostPort(address)
	if n, convErr := strconv.Atoi(port); err != nil || convErr != nil || host == "" || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("%w: the address must be host:port", ErrInput)
	}
	return name, address, nil
}

// Approve accepts a pending registration as a new host called name, or, with
// replace set to a host's ID, as that host rebuilt: it keeps its ID and name.
// The server will dial it at address.
func (r *Registry) Approve(ctx context.Context, registrationID, name, address, replace string) (store.Host, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reg, err := r.db.Registration(ctx, registrationID)
	if err != nil {
		return store.Host{}, err
	}
	if reg.Status != store.RegistrationPending {
		return store.Host{}, fmt.Errorf("%w: the registration is %s", ErrInput, reg.Status)
	}
	hostID := reg.ID
	if replace != "" {
		old, err := r.db.Host(ctx, replace)
		if err != nil {
			return store.Host{}, err
		}
		hostID, name = old.ID, old.Name
	}
	name, address, err = CheckHost(name, address)
	if err != nil {
		return store.Host{}, err
	}
	agentCert, err := x509.ParseCertificate(reg.Certificate)
	if err != nil {
		return store.Host{}, fmt.Errorf("the agent's certificate: %w", err)
	}
	issued, err := r.ca.SignAgent(hostID, agentCert.PublicKey)
	if err != nil {
		return store.Host{}, err
	}
	host := store.Host{ID: hostID, Name: name, Address: address, Hostname: reg.Hostname, Certificate: issued}
	if err := r.db.Approve(ctx, reg.ID, host, replace != ""); err != nil {
		return store.Host{}, err
	}
	return r.db.Host(ctx, hostID)
}
