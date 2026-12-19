// Package fleet is the server's side of talking to approved agents: it dials
// them, records what they report and renews their certificates.
package fleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/outbuf"
	"github.com/voidgrid/voidgrid-stack/internal/pki"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	every       = 15 * time.Second
	callTimeout = 10 * time.Second
	// onlineFor is how long after it last answered a host still counts as
	// online, if nothing has failed since.
	onlineFor = 3 * every
)

// Info is what an agent last reported.
type Info struct {
	Version        string     `json:"version"`
	DockerVersion  string     `json:"docker_version,omitempty"`
	DockerError    string     `json:"docker_error,omitempty"`
	ComposeVersion string     `json:"compose_version,omitempty"`
	ComposeError   string     `json:"compose_error,omitempty"`
	StackDirs      []StackDir `json:"stack_dirs,omitempty"`
}

// StackDir is what the agent may do in one stack directory.
type StackDir struct {
	Path     string `json:"path"`
	Readable bool   `json:"readable"`
	Writable bool   `json:"writable"`
	Error    string `json:"error,omitempty"`
}

// InfoOf reads what a host last reported.
func InfoOf(h store.Host) Info {
	var info Info
	if h.Info != "" {
		if err := json.Unmarshal([]byte(h.Info), &info); err != nil {
			slog.Error("stored host report", "host", h.Name, "err", err)
		}
	}
	return info
}

// Online reports whether the host answered recently.
func Online(h store.Host) bool { return h.LastError == "" && time.Since(h.LastSeen) < onlineFor }

// Fleet dials the hosts.
type Fleet struct {
	db     *store.Store
	ca     *pki.CA
	client tls.Certificate
	// renewBefore is how long before expiry an agent's certificate is replaced.
	renewBefore time.Duration

	base context.Context // for work that outlives a request: following jobs
	wg   sync.WaitGroup

	mu     sync.Mutex
	listed map[string]listed         // by host ID; never stored, the hosts hold the truth
	live   map[string]*outbuf.Buffer // output of jobs being followed, by job ID
	avail  map[string]availability   // what the last update check of a stack found
	batch  batches
}

// New returns a Fleet that dials with client, a certificate issued by ca. Jobs
// are followed until base ends.
func New(base context.Context, db *store.Store, ca *pki.CA, client tls.Certificate) *Fleet {
	return &Fleet{
		db: db, ca: ca, client: client, renewBefore: pki.AgentRenewBefore, base: base,
		listed: map[string]listed{}, live: map[string]*outbuf.Buffer{}, avail: map[string]availability{},
	}
}

// Wait returns when the jobs being followed have stopped, which they do when
// the context given to New ends.
func (f *Fleet) Wait() { f.wg.Wait() }

// Run checks every host and lists its stacks now and then until ctx ends. The
// two run apart, so a host slow to parse its files still shows as online.
func (f *Fleet) Run(ctx context.Context) {
	f.resume(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { repeat(ctx, f.CheckAll) })
	wg.Go(func() { repeat(ctx, f.ListAll) })
	wg.Go(func() { f.refreshLoop(ctx) })
	wg.Wait()
	f.Wait()
}

func repeat(ctx context.Context, do func(context.Context)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		do(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CheckAll checks every host at once, so a dead one delays no other.
func (f *Fleet) CheckAll(ctx context.Context) {
	hosts, err := f.db.Hosts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("list hosts", "err", err)
		}
		return
	}
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Go(func() { f.check(ctx, h) })
	}
	wg.Wait()
}

func (f *Fleet) check(ctx context.Context, h store.Host) {
	info, err := f.ping(ctx, h)
	if ctx.Err() != nil {
		return // shutting down is not the host's fault
	}
	failure := ""
	if err != nil {
		failure = err.Error()
		if s, ok := status.FromError(err); ok {
			failure = s.Message()
		}
		if h.LastError == "" {
			slog.Warn("cannot reach a host", "host", h.Name, "address", h.Address, "err", failure)
		}
	}
	if err := f.db.HostChecked(ctx, h.ID, info, failure); err != nil {
		slog.Error("record a host check", "host", h.Name, "err", err)
	}
}

// ping asks the host for its report and renews its certificate when due.
func (f *Fleet) ping(ctx context.Context, h store.Host) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Debug("close the connection to a host", "err", err)
		}
	}()
	client := agentpb.NewAgentClient(conn)
	res, err := client.Ping(ctx, &agentpb.PingRequest{})
	if err != nil {
		return "", err
	}
	if res.GetHostId() != h.ID {
		return "", errors.New("the agent at this address belongs to another host")
	}
	info := Info{
		Version: res.GetVersion(), DockerVersion: res.GetDockerVersion(), DockerError: res.GetDockerError(),
		ComposeVersion: res.GetComposeVersion(), ComposeError: res.GetComposeError(),
	}
	for _, d := range res.GetStackDirs() {
		info.StackDirs = append(info.StackDirs, StackDir{Path: d.GetPath(), Readable: d.GetReadable(), Writable: d.GetWritable(), Error: d.GetError()})
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	if err := f.renew(ctx, client, h, presented); err != nil {
		slog.Warn("renew a host's certificate", "host", h.Name, "err", err)
	}
	return string(raw), nil
}

// dial connects to a host. Only the certificate recorded for it is accepted, or
// the one being renewed to: a replaced agent's certificate is still signed by
// the CA and must not pass. presented receives the one the agent showed.
func (f *Fleet) dial(h store.Host, presented *[]byte) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///"+h.Address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{f.client},
		RootCAs:      f.ca.Pool(),
		ServerName:   pki.AgentName(h.ID),
		VerifyConnection: func(cs tls.ConnectionState) error {
			got := cs.PeerCertificates[0].Raw
			if !equal(got, h.Certificate) && !equal(got, h.NextCertificate) {
				return errors.New("the agent's certificate is not the one issued to this host")
			}
			*presented = got
			return nil
		},
	})))
}

func equal(a, b []byte) bool { return len(b) > 0 && string(a) == string(b) }

// renew replaces a certificate near its end. Both old and new are accepted until
// the agent is seen using the new one, so a lost reply strands nobody.
func (f *Fleet) renew(ctx context.Context, client agentpb.AgentClient, h store.Host, presented []byte) error {
	if equal(presented, h.NextCertificate) {
		return f.db.FinishRenewal(ctx, h.ID, presented)
	}
	cert, err := x509.ParseCertificate(presented)
	if err != nil {
		return err
	}
	if time.Until(cert.NotAfter) > f.renewBefore {
		return nil
	}
	next, err := f.ca.SignAgent(h.ID, cert.PublicKey)
	if err != nil {
		return err
	}
	if err := f.db.StartRenewal(ctx, h.ID, next); err != nil {
		return err
	}
	if _, err := client.RenewCertificate(ctx, &agentpb.RenewCertificateRequest{CertDer: next, CaDer: f.ca.Cert.Raw}); err != nil {
		return fmt.Errorf("send the new certificate: %w", err)
	}
	return f.db.FinishRenewal(ctx, h.ID, next)
}
