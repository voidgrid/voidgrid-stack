// Package agent is the agent role: it registers with the server, waits to be
// approved, and then answers the server's calls.
package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/enroll"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/version"
)

const (
	callTimeout = 15 * time.Second
	pollEvery   = 5 * time.Second
	maxBackoff  = 5 * time.Minute
)

// Agent is this host's identity: a key, a self-signed certificate over it that
// the server knows it by until it is approved, and after that the certificate
// the server issued.
type Agent struct {
	dir       string
	key       *ecdsa.PrivateKey
	hostname  string
	bootstrap tls.Certificate

	mu       sync.Mutex // guards enrolled
	enrolled *identity  // nil until approved
}

// Load reads the agent's identity from dir, creating it on first use.
func Load(dir string) (*Agent, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	key, err := pki.LoadOrCreateKey(filepath.Join(dir, "agent.key"))
	if err != nil {
		return nil, err
	}
	certPath := filepath.Join(dir, "bootstrap.crt")
	var der []byte
	cert, err := pki.ReadCert(certPath)
	switch {
	case err == nil && !key.PublicKey.Equal(cert.PublicKey):
		return nil, fmt.Errorf("%s does not match the key next to it", certPath)
	case err == nil:
		der = cert.Raw
	case errors.Is(err, os.ErrNotExist):
		if der, err = pki.SelfSigned(key, "voidgrid-stack agent"); err != nil {
			return nil, err
		}
		if err := pki.WriteCert(certPath, der); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("hostname: %w", err)
	}
	a := &Agent{dir: dir, key: key, hostname: hostname, bootstrap: pki.TLSCert(der, key)}
	a.enrolled, err = a.loadIdentity()
	return a, err
}

// Fingerprint is what the server shows for this agent's registration, so a
// person can check they approve this agent and not another holder of the token.
func (a *Agent) Fingerprint() string {
	return hex.EncodeToString(pki.Fingerprint(a.bootstrap.Certificate[0]))
}

// RegisterConfig says where and how to register.
type RegisterConfig struct {
	Server     string // host:port of the server's registration port
	Token      enroll.Token
	ListenPort int32         // where the server will dial this agent
	PollEvery  time.Duration // 0 means 5 seconds
}

// Register announces the agent and then waits for a decision, retrying through
// failures. It returns nil once the agent is approved and has its certificate.
func (a *Agent) Register(ctx context.Context, cfg RegisterConfig) error {
	if cfg.PollEvery <= 0 {
		cfg.PollEvery = pollEvery
	}
	conn, err := a.dial(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Debug("close the registration connection", "err", err)
		}
	}()
	client := agentpb.NewRegistryClient(conn)

	if a.ID() != "" {
		return nil
	}
	registered, rejected := false, false
	backoff := cfg.PollEvery
	for {
		wait := cfg.PollEvery
		err := func() error {
			call, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			if !registered {
				_, err := client.Register(call, &agentpb.RegisterRequest{
					Secret: cfg.Token.Secret, Hostname: a.hostname, Version: version.Version, ListenPort: cfg.ListenPort,
				})
				if err != nil {
					return err
				}
				registered = true
				slog.Info("registered: approve this agent on the server after checking that the fingerprint matches",
					"server", cfg.Server, "fingerprint", a.Fingerprint())
				return nil
			}
			res, err := client.Poll(call, &agentpb.PollRequest{})
			if status.Code(err) == codes.NotFound {
				registered = false // the server forgot it: start again
				return nil
			}
			if err != nil {
				return err
			}
			if res.GetStatus() == agentpb.RegistrationStatus_REGISTRATION_STATUS_APPROVED {
				if err := a.enroll(res.GetAgentId(), res.GetCertDer(), res.GetCaDer()); err != nil {
					return fmt.Errorf("install the certificate: %w", err)
				}
				slog.Info("approved", "id", a.ID())
				return nil
			}
			now := res.GetStatus() == agentpb.RegistrationStatus_REGISTRATION_STATUS_REJECTED
			if now && !rejected {
				slog.Warn("the server rejected this agent")
			}
			rejected = now
			return nil
		}()
		if a.ID() != "" {
			return nil
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			slog.Warn("registration failed; will retry", "server", cfg.Server, "err", err, "retry_in", backoff.String())
			wait, backoff = backoff, min(backoff*2, maxBackoff)
		default:
			backoff = cfg.PollEvery
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// dial connects to the registration port, trusting only the certificate the
// join token pins.
//
// InsecureSkipVerify is set because Go's usual check cannot apply: that
// certificate is self-signed and names no host, and an agent that has not
// enrolled has no CA. VerifyConnection replaces the check, and runs on every
// connection, resumed ones included: a server that does not hold the pinned
// certificate, so a wrong host or someone in between, is refused. The gosec
// finding is excluded for this file alone in .golangci.yml. Do not widen that,
// and do not remove VerifyConnection.
func (a *Agent) dial(cfg RegisterConfig) (*grpc.ClientConn, error) {
	return grpc.NewClient(cfg.Server, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{a.bootstrap},
		InsecureSkipVerify: true, // see above: VerifyConnection checks the pin instead
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !cfg.Token.Matches(cs.PeerCertificates[0].Raw) {
				return errors.New("the server's certificate does not match the join token (wrong server, or an old token)")
			}
			return nil
		},
	})))
}
