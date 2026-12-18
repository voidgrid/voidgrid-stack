package agent

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/images"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/runner"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/version"
)

// Host is what the agent looks at on its machine.
type Host struct {
	DockerSocket string
	StackDirs    []string
	// Compose runs docker compose. Nil means the docker command on this host.
	Compose Compose
	// Registry asks image registries. Nil means the real ones, anonymously.
	Registry Registry
	// HealthWait, HealthPoll and HealthSettle tune how an update waits for the
	// new image to come up; zero is two minutes, two seconds and ten seconds.
	HealthWait, HealthPoll, HealthSettle time.Duration
}

type service struct {
	agentpb.UnimplementedAgentServer
	agent   *Agent
	host    Host
	compose Compose
	finder  *stacks.Finder
	runner  *runner.Runner
	// writeMu keeps two saves from interleaving their read, copy and rename.
	writeMu sync.Mutex
	// version is this host's Compose, once known.
	versionMu sync.Mutex
	version   string
	registry  Registry
	// recMu guards the records of what updates replaced.
	recMu sync.Mutex
	// logCfg remembers how containers keep their logs.
	logCfg logConfigs
}

// Server returns the agent's gRPC server.
func (a *Agent) Server(host Host) *grpc.Server {
	s := grpc.NewServer(a.serverOptions()...)
	if host.Compose == nil {
		host.Compose = dockerCompose{client: docker.New(host.DockerSocket)}
	}
	if host.Registry == nil {
		host.Registry = &images.Client{}
	}
	agentpb.RegisterAgentServer(s, &service{
		registry: host.Registry,
		agent:    a, host: host, compose: host.Compose, finder: newFinder(host, host.Compose), runner: runner.New(newID),
	})
	return s
}

// serverOptions is the gate every call passes, single or streaming.
func (a *Agent) serverOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(a.tlsConfig())),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if err := a.allow(ctx); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			if err := a.allow(stream.Context()); err != nil {
				return err
			}
			return handler(srv, stream)
		}),
	}
}

// tlsConfig picks the identity per connection, so approval takes effect without
// a restart. Once approved, only the server's certificate gets a connection.
func (a *Agent) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			id := a.identity()
			if id == nil {
				return &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"}, Certificates: []tls.Certificate{a.bootstrap}}, nil
			}
			roots := x509.NewCertPool()
			roots.AddCert(id.ca)
			return &tls.Config{
				MinVersion:   tls.VersionTLS13,
				NextProtos:   []string{"h2"},
				Certificates: []tls.Certificate{id.cert},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    roots,
				// VerifyConnection runs on resumed sessions too.
				VerifyConnection: requireServer,
			}, nil
		},
	}
}

func requireServer(cs tls.ConnectionState) error {
	if len(cs.VerifiedChains) == 0 || cs.VerifiedChains[0][0].Subject.CommonName != pki.ServerName {
		return errors.New("the client certificate is not the voidgrid-stack server's")
	}
	return nil
}

// allow refuses a call unless the agent is approved and the connection showed
// the server's certificate. It also covers a connection opened before approval,
// when none was asked for.
func (a *Agent) allow(ctx context.Context) error {
	if a.identity() == nil {
		return status.Error(codes.FailedPrecondition, "this agent is not approved")
	}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || requireServer(info.State) != nil {
		return status.Error(codes.Unauthenticated, "the server's certificate is required")
	}
	return nil
}

// Ping implements the Agent service.
func (s *service) Ping(ctx context.Context, _ *agentpb.PingRequest) (*agentpb.PingResponse, error) {
	out := &agentpb.PingResponse{HostId: s.agent.ID(), Hostname: s.agent.hostname, Version: version.Version}
	var err error
	if out.DockerVersion, err = docker.New(s.host.DockerSocket).Version(ctx); err != nil {
		out.DockerError = err.Error()
	}
	if out.ComposeVersion, err = docker.ComposeVersion(ctx); err != nil {
		out.ComposeError = err.Error()
	}
	for _, path := range s.host.StackDirs {
		out.StackDirs = append(out.StackDirs, checkDir(path))
	}
	return out, nil
}

// Permission bits for access(2).
const (
	mayExecute = 1
	mayWrite   = 2
	mayRead    = 4
)

// checkDir asks the kernel what the agent may do in a stack directory, without
// writing anything there. A read-only mount shows as not writable.
func checkDir(path string) *agentpb.StackDir {
	out := &agentpb.StackDir{Path: path}
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		out.Error = err.Error()
		return out
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		out.Error = "not a directory"
		return out
	}
	out.Readable = syscall.Access(path, mayRead|mayExecute) == nil
	out.Writable = syscall.Access(path, mayWrite|mayExecute) == nil
	return out
}

// RenewCertificate installs a new certificate for this agent. Nothing about who
// the agent is can change this way: it must be for the same host ID and key, and
// the CA must have the key of the CA already trusted.
func (s *service) RenewCertificate(_ context.Context, req *agentpb.RenewCertificateRequest) (*agentpb.RenewCertificateResponse, error) {
	current := s.agent.identity()
	if current == nil {
		return nil, status.Error(codes.FailedPrecondition, "this agent is not approved")
	}
	ca, err := x509.ParseCertificate(req.GetCaDer())
	if err != nil || !ca.IsCA {
		return nil, status.Error(codes.InvalidArgument, "invalid CA certificate")
	}
	key, ok := ca.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !key.Equal(current.ca.PublicKey) {
		return nil, status.Error(codes.PermissionDenied, "the CA is not the one this agent trusts")
	}
	if err := s.agent.verify(current.id, req.GetCertDer(), ca); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.agent.install(current.id, req.GetCertDer(), ca); err != nil {
		slog.Error("install the renewed certificate", "err", err)
		return nil, status.Error(codes.Internal, "could not save the certificate")
	}
	slog.Info("certificate renewed")
	return &agentpb.RenewCertificateResponse{}, nil
}
