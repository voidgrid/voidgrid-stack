// Package pki holds the private CA and the certificate plumbing for agents.
// Keys are ECDSA P-256. Files are PEM, written atomically.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// How long before a certificate expires it is replaced. The server checks its
// own at every start, and an agent's every time it reaches it.
const (
	caRenewBefore       = 2 * 365 * 24 * time.Hour
	clientRenewBefore   = 365 * 24 * time.Hour
	registryRenewBefore = 30 * 24 * time.Hour
	// AgentRenewBefore is the same for an agent's certificate.
	AgentRenewBefore = 365 * 24 * time.Hour
)

// ServerName is the name in the server's client certificate. Agents accept no
// other.
const ServerName = "voidgrid-stack-server"

// AgentName is the name in an agent's certificate that the server checks when
// it dials. Agents are dialled at any address, so the name is made up.
func AgentName(hostID string) string { return hostID + ".agent.voidgrid-stack.invalid" }

// Pool returns a pool holding only this CA.
func (ca *CA) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	return pool
}

// SignAgent issues the certificate for host hostID over pub, the public key in
// the agent's own self-signed certificate. No signing request is needed: the
// registration handshake already proved the agent holds that key.
func (ca *CA) SignAgent(hostID string, pub any) ([]byte, error) {
	key, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("the agent's key is not an ECDSA key")
	}
	return issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: hostID},
		DNSNames:    []string{AgentName(hostID)},
		NotAfter:    time.Now().AddDate(10, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca.Cert, key, ca.Key)
}

// LoadOrCreateClientCert loads the certificate the server dials agents with,
// issuing it on first use and again, with a new key, near its end.
func (ca *CA) LoadOrCreateClientCert(dir string) (tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	cert, err := ReadCert(certPath)
	switch {
	case err == nil && time.Until(cert.NotAfter) > clientRenewBefore:
		key, err := LoadOrCreateKey(keyPath)
		if err != nil {
			return tls.Certificate{}, err
		}
		return TLSCert(cert.Raw, key), nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return tls.Certificate{}, err
	}
	if err := os.Remove(keyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return tls.Certificate{}, err
	}
	key, err := LoadOrCreateKey(keyPath)
	if err != nil {
		return tls.Certificate{}, err
	}
	der, err := issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: ServerName},
		NotAfter:    time.Now().AddDate(10, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return TLSCert(der, key), WriteCert(certPath, der)
}

// CA is the server's private certificate authority.
type CA struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
}

// LoadOrCreateCA loads ca.crt and ca.key from dir, creating them on first use.
// A certificate near its end is made again for the same key, so everything it
// signed still verifies.
func LoadOrCreateCA(dir string) (*CA, error) {
	certPath, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	key, err := LoadOrCreateKey(keyPath)
	if err != nil {
		return nil, err
	}
	cert, err := ReadCert(certPath)
	switch {
	case err == nil && !key.PublicKey.Equal(cert.PublicKey):
		return nil, fmt.Errorf("%s does not match %s", keyPath, certPath)
	case err == nil && time.Until(cert.NotAfter) > caRenewBefore:
		return &CA{Cert: cert, Key: key}, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}

	der, err := sign(&x509.Certificate{
		Subject:               pkix.Name{CommonName: "voidgrid-stack CA"},
		NotAfter:              time.Now().AddDate(20, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, key)
	if err != nil {
		return nil, err
	}
	if err := WriteCert(certPath, der); err != nil {
		return nil, err
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, Key: key}, nil
}

// LoadOrCreateRegistryCert loads the certificate the registration port
// presents. Agents check it against the pin in their join token, not a CA.
// Replacing it, near its end, changes the join token.
func LoadOrCreateRegistryCert(dir string) (tls.Certificate, error) {
	certPath := filepath.Join(dir, "registry.crt")
	key, err := LoadOrCreateKey(filepath.Join(dir, "registry.key"))
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := ReadCert(certPath)
	switch {
	case err == nil && time.Until(cert.NotAfter) > registryRenewBefore:
		return TLSCert(cert.Raw, key), nil
	case err == nil:
		slog.Warn("the registration certificate is about to expire and is being replaced: the join token changes")
	case !errors.Is(err, fs.ErrNotExist):
		return tls.Certificate{}, err
	}
	der, err := SelfSigned(key, "voidgrid-stack registration")
	if err != nil {
		return tls.Certificate{}, err
	}
	return TLSCert(der, key), WriteCert(certPath, der)
}

// SelfSigned returns a self-signed server certificate for key.
func SelfSigned(key *ecdsa.PrivateKey, commonName string) ([]byte, error) {
	return sign(&x509.Certificate{
		Subject:     pkix.Name{CommonName: commonName},
		NotAfter:    time.Now().AddDate(10, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, key)
}

// sign self-signs template with key, filling in its serial number and start.
func sign(template *x509.Certificate, key *ecdsa.PrivateKey) ([]byte, error) {
	return issue(template, template, &key.PublicKey, key)
}

// issue signs template for pub with the parent's key.
func issue(template, parent *x509.Certificate, pub *ecdsa.PublicKey, signer *ecdsa.PrivateKey) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	template.SerialNumber = serial
	template.NotBefore = time.Now().Add(-time.Hour) // allow for clocks that differ
	return x509.CreateCertificate(rand.Reader, template, parent, pub, signer)
}

// TLSCert pairs a DER certificate with its key.
func TLSCert(der []byte, key *ecdsa.PrivateKey) tls.Certificate {
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// Fingerprint is the SHA-256 of a DER certificate.
func Fingerprint(der []byte) []byte {
	sum := sha256.Sum256(der)
	return sum[:]
}

// LoadOrCreateKey reads the key at path, creating one on first use.
func LoadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	der, err := readPEM(path, "EC PRIVATE KEY")
	if err == nil {
		return x509.ParseECPrivateKey(der)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	if der, err = x509.MarshalECPrivateKey(key); err != nil {
		return nil, err
	}
	return key, writeFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

// WriteCert saves a certificate.
func WriteCert(path string, der []byte) error {
	return writeFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// ReadCert loads a certificate.
func ReadCert(path string) (*x509.Certificate, error) {
	der, err := readPEM(path, "CERTIFICATE")
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// writeFile replaces path in one step, so a reader never sees half a file.
func writeFile(path string, data []byte, mode fs.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if remove := os.Remove(f.Name()); remove != nil && !errors.Is(remove, fs.ErrNotExist) {
			err = errors.Join(err, remove)
		}
	}()
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func readPEM(path, kind string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil || block.Type != kind {
		return nil, fmt.Errorf("%s: no %s PEM block", path, kind)
	}
	return block.Bytes, nil
}
