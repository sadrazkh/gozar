package certs

import (
	"crypto/tls"
	"net"
	"net/http"
	"slices"

	"github.com/caddyserver/certmagic"

	"gozar/internal/model"
)

const acmeTLS = "acme-tls/1" // RFC 8737

// TLSConfig is for the public HTTPS listener. Handshakes for hostnames without
// a certificate fail at once.
func (m *Manager) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1", acmeTLS},
		// Returning neither certificate nor error makes crypto/tls answer
		// with the alert "unrecognized name".
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			host := model.NormalizeHost(hello.ServerName)
			if slices.Equal(hello.SupportedProtos, []string{acmeTLS}) {
				if _, ours := certmagic.GetACMEChallenge(host); !ours {
					return nil, nil
				}
				return m.view.Load().cas[0].cfg.GetCertificate(hello)
			}
			v := m.view.Load()
			if c := v.custom[host]; c != nil {
				return c, nil
			}
			if c, ok := v.find(host); ok {
				return &c.Certificate, nil
			}
			return nil, nil
		},
	}
}

// Has reports whether visitors can use HTTPS for host right now.
func (m *Manager) Has(host string) bool {
	v := m.view.Load()
	_, ok := v.find(host)
	return ok || v.custom[host] != nil
}

// PanelTLSConfig is for the panel's listener. It always has an answer, if only
// a self-signed one: the panel has to be reachable by address before any DNS
// is set up.
func (m *Manager) PanelTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			v := m.view.Load()
			if host := model.NormalizeHost(hello.ServerName); host != "" && host == v.panelHost {
				if c, ok := v.find(host); ok {
					return &c.Certificate, nil
				}
			}
			return m.self.Load(), nil
		},
	}
}

// HTTPChallenge answers the HTTP-01 challenges of our own orders. Anything
// else goes to next, as an origin may be renewing its own certificate through
// us.
func (m *Manager) HTTPChallenge(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if certmagic.LooksLikeHTTPChallenge(r) {
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			if c, ok := certmagic.GetACMEChallenge(model.NormalizeHost(host)); ok &&
				certmagic.SolveHTTPChallenge(m.zlog, w, r, c.Challenge) {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
