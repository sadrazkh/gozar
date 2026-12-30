package certs

import (
	"context"
	"crypto/x509"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/mholt/acmez/v3/acme"
)

// issueTimeout bounds one order. It has to stay below the engine's own limit
// on how long everybody is sent to the edge for a validation.
const issueTimeout = 5 * time.Minute

var errNotAllowed = errors.New("DNS does not point here, no certificate requested")

// ca is a client of a certificate authority, normally a certmagic.ACMEIssuer.
type ca interface {
	certmagic.Issuer
	certmagic.PreChecker
	certmagic.RenewalInfoGetter
}

func newACME(cfg *certmagic.Config, staging bool, email string) ca {
	directory := certmagic.LetsEncryptProductionCA
	if staging {
		directory = certmagic.LetsEncryptStagingCA
	}
	return certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA: directory, Email: email, Agreed: true, Logger: cfg.Logger,
		DisableDistributedSolvers: true, // the challenges are in this process's memory
	})
}

// authority is a CA with the certificates it gave us.
type authority struct {
	m       *Manager
	staging bool
	cache   *certmagic.Cache
	cfg     *certmagic.Config
	ca      atomic.Pointer[ca]
}

func (m *Manager) newAuthority(staging bool) *authority {
	a := &authority{m: m, staging: staging}
	ready := make(chan struct{})
	a.cache = certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert:   func(certmagic.Certificate) (*certmagic.Config, error) { <-ready; return a.cfg, nil },
		RenewCheckInterval: m.tune.renewEvery,
		Logger:             m.zlog,
	})
	a.cfg = certmagic.New(a.cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: m.o.Dir},
		Logger:  m.zlog,
		Issuers: []certmagic.Issuer{a},
		// Let's Encrypt has no OCSP any more, and others' may be unreachable.
		OCSP: certmagic.OCSPConfig{DisableStapling: true},
	})
	a.setEmail(m.email)
	close(ready)
	return a
}

func (a *authority) setEmail(email string) {
	c := a.m.tune.newCA(a.cfg, a.staging, email)
	a.ca.Store(&c)
}

// cached returns the certificate of host that is valid longest. It may have
// expired.
func (a *authority) cached(host string) (best certmagic.Certificate, ok bool) {
	for _, c := range a.cache.AllMatchingCertificates(host) {
		if !ok || c.Leaf.NotAfter.After(best.Leaf.NotAfter) {
			best, ok = c, true
		}
	}
	return best, ok
}

// valid returns the certificate of host unless it has expired.
func (a *authority) valid(host string) (certmagic.Certificate, bool) {
	c, ok := a.cached(host)
	return c, ok && !c.Expired()
}

// load caches a stored certificate.
func (a *authority) load(ctx context.Context, host string) error {
	if _, ok := a.cached(host); ok {
		return nil
	}
	_, err := a.cfg.CacheManagedCertificate(ctx, host)
	return err
}

// ensure makes one attempt to have a certificate that is not due for renewal.
func (a *authority) ensure(ctx context.Context, host string) error {
	if c, ok := a.cached(host); ok && c.NeedsRenewal(a.cfg) {
		// ManageSync would leave this to certmagic's slow retries.
		if err := a.cfg.RenewCertSync(ctx, host, false); err != nil {
			return err
		}
		_, err := a.cfg.CacheManagedCertificate(ctx, host)
		return err
	}
	return a.cfg.ManageSync(ctx, []string{host})
}

// IssuerKey implements certmagic.Issuer.
func (a *authority) IssuerKey() string { return (*a.ca.Load()).IssuerKey() }

// PreCheck implements certmagic.PreChecker. Whatever certmagic thinks, there is
// nobody at a terminal who could answer questions.
func (a *authority) PreCheck(ctx context.Context, names []string, _ bool) error {
	return (*a.ca.Load()).PreCheck(ctx, names, false)
}

// GetRenewalInfo implements certmagic.RenewalInfoGetter.
func (a *authority) GetRenewalInfo(ctx context.Context, c certmagic.Certificate) (acme.RenewalInfo, error) {
	if err := a.m.acquire(ctx); err != nil {
		return acme.RenewalInfo{}, err
	}
	defer a.m.release()
	return (*a.ca.Load()).GetRenewalInfo(ctx, c)
}

// Issue implements certmagic.Issuer. Every order passes through here, a first
// one and a scheduled renewal alike, but not the waiting between attempts. So
// this is where validators, who come from several countries, are let through
// to the edge.
func (a *authority) Issue(ctx context.Context, csr *x509.CertificateRequest) (*certmagic.IssuedCertificate, error) {
	m, host := a.m, csr.DNSNames[0]
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.release()
	m.mu.Lock()
	s := m.sites[host]
	if s == nil || !s.issue {
		m.mu.Unlock()
		return nil, errNotAllowed
	}
	s.issuing = true
	m.mu.Unlock()

	m.o.Engine.BeginACME(host)
	defer m.o.Engine.EndACME(host)
	orderCtx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	m.log.Info("requesting a certificate", "host", host, "staging", a.staging)
	cert, err := (*a.ca.Load()).Issue(orderCtx, csr)

	m.mu.Lock()
	defer m.mu.Unlock()
	s.issuing = false
	switch {
	case err == nil:
		s.err = ""
		m.log.Info("certificate issued", "host", host, "staging", a.staging)
	case ctx.Err() == nil: // otherwise we stopped it ourselves
		s.err = describe(err)
		m.log.Warn("certificate request failed", "host", host, "staging", a.staging, "err", err)
	}
	return cert, err
}

func (m *Manager) acquire(ctx context.Context) error {
	select {
	case m.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) release() { <-m.slots }

// describe shortens an error for the panel. The CA's own explanation is the
// useful part when there is one.
func describe(err error) string {
	msg := err.Error()
	var p acme.Problem
	if errors.As(err, &p) {
		msg = strings.TrimPrefix(p.Type, acme.ProblemTypeNamespace) + ": " + p.Detail
		if len(p.Subproblems) > 0 {
			msg += " " + p.Subproblems[0].Detail
		}
	}
	const limit = 300
	if r := []rune(msg); len(r) > limit {
		msg = string(r[:limit]) + "…"
	}
	return msg
}
