package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/voidgrid/voidgrid-stack/internal/pki"
)

const (
	certFile = "agent.crt"
	caFile   = "ca.crt"
)

// identity is what approval gives an agent.
type identity struct {
	id   string
	cert tls.Certificate
	ca   *x509.Certificate
}

// ID returns the host ID the server gave this agent, or "" before approval.
func (a *Agent) ID() string {
	if id := a.identity(); id != nil {
		return id.id
	}
	return ""
}

func (a *Agent) identity() *identity {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.enrolled
}

func (a *Agent) loadIdentity() (*identity, error) {
	cert, err := pki.ReadCert(filepath.Join(a.dir, certFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ca, err := pki.ReadCert(filepath.Join(a.dir, caFile))
	if err != nil {
		return nil, err
	}
	if !a.key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("%s does not match the agent's key", certFile)
	}
	return &identity{id: cert.Subject.CommonName, cert: pki.TLSCert(cert.Raw, a.key), ca: ca}, nil
}

// verify checks that certDER is a certificate for this agent, for host id,
// issued by ca.
func (a *Agent) verify(id string, certDER []byte, ca *x509.Certificate) error {
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return errors.New("invalid agent certificate")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: roots, DNSName: pki.AgentName(id), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("the certificate does not verify: %w", err)
	}
	if cert.Subject.CommonName != id || !a.key.PublicKey.Equal(cert.PublicKey) {
		return errors.New("the certificate is not for this agent")
	}
	return nil
}

// install saves a verified certificate and CA and starts using them.
func (a *Agent) install(id string, certDER []byte, ca *x509.Certificate) error {
	// The certificate last: its presence is what marks the agent enrolled, and
	// a renewed CA keeps its key, so the old certificate still verifies.
	if err := pki.WriteCert(filepath.Join(a.dir, caFile), ca.Raw); err != nil {
		return err
	}
	if err := pki.WriteCert(filepath.Join(a.dir, certFile), certDER); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.enrolled = &identity{id: id, cert: pki.TLSCert(certDER, a.key), ca: ca}
	return nil
}

// enroll installs what the server sent on approval. It is only reached over the
// registration connection, whose far end the join token pins.
func (a *Agent) enroll(id string, certDER, caDER []byte) error {
	ca, err := x509.ParseCertificate(caDER)
	if err != nil || !ca.IsCA || id == "" {
		return errors.New("invalid CA certificate or host ID")
	}
	if err := a.verify(id, certDER, ca); err != nil {
		return err
	}
	return a.install(id, certDER, ca)
}
