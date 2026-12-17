package pki

import (
	"bytes"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
)

func TestCertificatesSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := LoadOrCreateRegistryCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	registryAgain, err := LoadOrCreateRegistryCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.Cert.Equal(again.Cert) || !bytes.Equal(registry.Certificate[0], registryAgain.Certificate[0]) {
		t.Error("a restart made new certificates, which would break every enrolled agent")
	}
	if !ca.Cert.IsCA || ca.Cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("the CA cannot sign certificates")
	}
	for _, key := range []string{"ca.key", "registry.key"} {
		info, err := os.Stat(filepath.Join(dir, key))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v; want mode 600", key, info, err)
		}
	}
}
