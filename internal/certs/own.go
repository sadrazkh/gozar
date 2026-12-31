package certs

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"gozar/internal/model"
)

// ParseCustom checks a certificate uploaded for the given hosts, the domain's
// name first. reason is "" when it can be used, else invalid, key_mismatch,
// expired or wrong_host. Aliases it does not cover are fine.
func ParseCustom(certPEM, keyPEM string, hosts []string, now time.Time) (notAfter int64, reason string) {
	leaf := firstCert([]byte(certPEM))
	key := firstKey([]byte(keyPEM))
	if leaf == nil || key == nil {
		return 0, "invalid"
	}
	if pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool }); !ok || !pub.Equal(leaf.PublicKey) {
		return 0, "key_mismatch"
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		return 0, "invalid"
	}
	if !now.Before(leaf.NotAfter) {
		return 0, "expired"
	}
	if len(hosts) == 0 || leaf.VerifyHostname(hosts[0]) != nil {
		return 0, "wrong_host"
	}
	return leaf.NotAfter.Unix(), ""
}

func firstCert(data []byte) *x509.Certificate {
	for {
		var b *pem.Block
		if b, data = pem.Decode(data); b == nil {
			return nil
		}
		if b.Type == "CERTIFICATE" {
			c, _ := x509.ParseCertificate(b.Bytes)
			return c
		}
	}
}

func firstKey(data []byte) crypto.Signer {
	for {
		var b *pem.Block
		if b, data = pem.Decode(data); b == nil {
			return nil
		}
		if k, err := x509.ParsePKCS8PrivateKey(b.Bytes); err == nil {
			s, _ := k.(crypto.Signer)
			return s
		}
		if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
			return k
		}
		if k, err := x509.ParseECPrivateKey(b.Bytes); err == nil {
			return k
		}
		// Not a key, e.g. the EC PARAMETERS that openssl writes first.
	}
}

// parsedCert saves parsing an uploaded certificate on every Sync.
type parsedCert struct {
	src  model.CustomCert
	cert *tls.Certificate // nil when unusable
}

func (m *Manager) parseCustom(stored []model.CustomCert) map[int64]*tls.Certificate {
	parsed := make(map[int64]parsedCert, len(stored))
	out := make(map[int64]*tls.Certificate, len(stored))
	for _, c := range stored {
		p, ok := m.parsed[c.DomainID]
		if !ok || p.src != c {
			p = parsedCert{src: c}
			if pair, err := tls.X509KeyPair([]byte(c.CertPEM), []byte(c.KeyPEM)); err != nil {
				m.log.Error("an uploaded certificate is unusable", "domain_id", c.DomainID, "err", err)
			} else {
				p.cert = &pair
			}
		}
		parsed[c.DomainID] = p
		out[c.DomainID] = p.cert
	}
	m.parsed = parsed
	return out
}

// loadSelfSigned makes sure there is a certificate for reaching the panel by
// address. Browsers remember the exception an admin made for it, and an open
// panel loses its connection when it changes. So names that were added in the
// panel get into it at the next start.
func (m *Manager) loadSelfSigned(s *model.Settings) error {
	names := []string{"localhost"}
	for _, n := range []string{s.PanelHost, s.EdgeIPv4, s.EdgeIPv6} {
		if n != "" {
			names = append(names, n)
		}
	}
	fresh := func(c *tls.Certificate) bool { return time.Until(c.Leaf.NotAfter) > 30*24*time.Hour }
	if c := m.self.Load(); c != nil && fresh(c) {
		return nil
	}
	fits := func(c *tls.Certificate) bool {
		for _, n := range names {
			if c.Leaf.VerifyHostname(n) != nil {
				return false
			}
		}
		return fresh(c)
	}
	path := filepath.Join(m.o.Dir, "panel.pem") // key and certificate together, so they cannot disagree
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if c, err := tls.X509KeyPair(data, data); err == nil && fits(&c) {
		m.self.Store(&c)
		return nil
	}
	if data, err = selfSigned(append(names, localAddrs()...)); err != nil {
		return err
	}
	c, err := tls.X509KeyPair(data, data)
	if err != nil {
		return err
	}
	if err := writeSecret(path, data); err != nil {
		return err
	}
	m.self.Store(&c)
	m.log.Info("made a self-signed certificate for the panel", "path", path)
	return nil
}

func selfSigned(names []string) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	t := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Gozar panel"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			t.IPAddresses = append(t.IPAddresses, ip)
		} else {
			t.DNSNames = append(t.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, key.Public(), key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...), nil
}

// localAddrs returns the addresses of this machine's interfaces.
func localAddrs() []string {
	addrs, _ := net.InterfaceAddrs() // the certificate is still useful without them
	var out []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

// writeSecret replaces a file at once, readable by its owner only.
func writeSecret(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
