// Package certs gets, renews and serves the certificates of customer domains
// and of the panel.
//
// certmagic does the ACME work, storage and scheduled renewals. This package
// decides which hostnames may be requested, sends validators to the edge while
// one is, and picks the certificate of each handshake. Nothing is ever issued
// because of a handshake.
package certs

import (
	"context"
	"crypto/tls"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/certmagic"
	"go.uber.org/zap"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

// Options configures a Manager.
type Options struct {
	Dir    string // certmagic's storage and the panel's self-signed certificate
	Engine *engine.Engine
	// HostOK reports whether public DNS points a host here. Certificates are
	// requested only then: failed validations are rate-limited by the CA.
	HostOK func(domainID int64, host string) bool
	Log    *slog.Logger
}

// tuning holds what tests replace.
type tuning struct {
	newCA      func(cfg *certmagic.Config, staging bool, email string) ca
	renewEvery time.Duration
	retry      []time.Duration
}

// retryAfter spaces the attempts at a first certificate. Let's Encrypt allows
// five failed validations per hostname and hour.
var retryAfter = []time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour}

// Manager implements ports.Certs.
type Manager struct {
	o    Options
	tune tuning
	log  *slog.Logger
	zlog *zap.Logger

	ctx    context.Context // ends with Close
	cancel context.CancelFunc
	wg     sync.WaitGroup
	slots  chan struct{} // limits concurrent use of the CA
	view   atomic.Pointer[view]
	self   atomic.Pointer[tls.Certificate] // the panel's own

	// certmagic must never be entered with mu held if it may call back into
	// Issue, which takes it.
	mu     sync.Mutex
	prod   *authority
	stag   *authority // nil unless Settings.ACMEStaging
	email  string
	sites  map[string]*site
	parsed map[int64]parsedCert
}

// site is a hostname with an automatic certificate.
type site struct {
	issue   bool // false: serve a stored certificate, but do not ask for one
	cancel  context.CancelFunc
	issuing bool
	err     string // why the last attempt failed
}

// view is what handshakes need, replaced as a whole by Sync.
type view struct {
	auto      map[string]bool
	custom    map[string]*tls.Certificate
	panelHost string
	cas       []*authority // in order of preference
}

// find returns the valid automatic certificate of a host.
func (v *view) find(host string) (certmagic.Certificate, bool) {
	if v.auto[host] {
		for _, a := range v.cas {
			if c, ok := a.valid(host); ok {
				return c, true
			}
		}
	}
	return certmagic.Certificate{}, false
}

// New loads the stored certificates and starts requesting missing ones.
func New(o Options) (*Manager, error) {
	return newManager(o, tuning{newCA: newACME, retry: retryAfter})
}

func newManager(o Options, tune tuning) (*Manager, error) {
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{o: o, tune: tune, log: o.Log, zlog: zap.New(slogCore{o.Log.Handler()}),
		slots: make(chan struct{}, 10), sites: map[string]*site{}, parsed: map[int64]parsedCert{}}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	s := &o.Engine.Snapshot().Settings
	if err := m.loadSelfSigned(s); err != nil {
		return nil, err
	}
	m.email = s.ACMEEmail
	m.prod = m.newAuthority(false)
	if err := m.Sync(context.Background()); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// Close stops all work in progress and waits for it.
func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock() // no Sync is starting anything after this
	prod, stag := m.prod, m.stag
	m.mu.Unlock()
	m.wg.Wait()
	prod.cache.Stop()
	if stag != nil {
		stag.cache.Stop()
	}
}

// Sync implements ports.Certs. It is cheap and safe to call at any time,
// also from an Engine.OnReload hook.
func (m *Manager) Sync(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return m.ctx.Err()
	}
	stored, err := m.o.Engine.Store.CustomCerts(ctx)
	if err != nil {
		return err
	}
	snap := m.o.Engine.Snapshot()
	m.applySettings(&snap.Settings)

	custom := m.parseCustom(stored)
	v := &view{auto: map[string]bool{}, custom: map[string]*tls.Certificate{}, panelHost: snap.Settings.PanelHost, cas: []*authority{m.prod}}
	if m.stag != nil {
		v.cas = append(v.cas, m.stag)
	}
	issue := map[string]bool{}
	for _, d := range snap.Domains {
		switch d.TLSMode {
		case model.TLSAuto:
			// A stored certificate stays in use after DNS has moved away or the
			// domain was disabled: visitors keep arriving for a while.
			for _, h := range hosts(snap, d) {
				issue[h] = d.Enabled && m.o.HostOK(d.ID, h)
			}
		case model.TLSCustom:
			if c := custom[d.ID]; c != nil {
				for _, h := range hosts(snap, d) {
					if c.Leaf.VerifyHostname(h) == nil {
						v.custom[h] = c
					}
				}
			}
		}
	}
	if v.panelHost != "" {
		issue[v.panelHost] = m.o.HostOK(model.ServerID, v.panelHost)
	}
	for h := range issue {
		v.auto[h] = true
	}
	m.view.Store(v)

	var gone []certmagic.SubjectIssuer
	for h, s := range m.sites {
		on, wanted := issue[h]
		if wanted && on == s.issue {
			continue
		}
		s.cancel()
		delete(m.sites, h)
		if !wanted {
			gone = append(gone, certmagic.SubjectIssuer{Subject: h})
		}
	}
	if len(gone) > 0 {
		for _, a := range v.cas {
			a.cache.RemoveManaged(gone)
		}
	}
	for h, on := range issue {
		if m.sites[h] == nil {
			m.start(h, on)
		}
	}
	return nil
}

// hosts is Snapshot.Routes without its walk over all domains, which only
// proxied records make necessary.
func hosts(snap *engine.Snapshot, d *engine.DomainState) []string {
	if d.Mode != model.ModeNS {
		return d.Hosts()
	}
	routes := snap.Routes(d.ID)
	out := make([]string, len(routes))
	for i, r := range routes {
		out[i] = r.Host
	}
	return out
}

// applySettings follows changes of the ACME settings and the panel's hostname.
func (m *Manager) applySettings(s *model.Settings) {
	if err := m.loadSelfSigned(s); err != nil {
		m.log.Error("renewing the panel's self-signed certificate failed, keeping the old one", "err", err)
	}
	if s.ACMEEmail != m.email {
		m.email = s.ACMEEmail
		m.prod.setEmail(m.email)
		if m.stag != nil {
			m.stag.setEmail(m.email)
		}
	}
	if s.ACMEStaging == (m.stag != nil) {
		return
	}
	if s.ACMEStaging {
		m.stag = m.newAuthority(true)
	} else {
		go m.stag.cache.Stop() // waits for its current round of maintenance
		m.stag = nil
	}
	for h, st := range m.sites {
		st.cancel()
		delete(m.sites, h)
	}
}

// start works on a host in the background. The caller holds mu.
func (m *Manager) start(host string, issue bool) {
	ctx, cancel := context.WithCancel(m.ctx)
	s := &site{issue: issue, cancel: cancel}
	m.sites[host] = s
	prod, stag := m.prod, m.stag
	m.wg.Go(func() {
		defer cancel()
		if !issue {
			for _, a := range []*authority{prod, stag} {
				if a == nil {
					continue
				}
				if err := a.load(ctx, host); err != nil && !errors.Is(err, fs.ErrNotExist) {
					m.log.Warn("loading a stored certificate failed", "host", host, "err", err)
				}
			}
			return
		}
		m.obtain(ctx, s, host, prod, stag)
	})
}

// obtain makes sure that host has a certificate, retrying until ctx ends.
func (m *Manager) obtain(ctx context.Context, s *site, host string, prod, stag *authority) {
	for n := 0; ; n++ {
		a := prod
		if stag != nil {
			// Staging is for trying things out. It must not replace the real
			// certificates of domains that already work.
			_ = prod.load(ctx, host) // on failure there is none to keep
			if _, ok := prod.valid(host); !ok {
				a = stag
			}
		}
		err := a.ensure(ctx, host)
		if err == nil || ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		if s.err == "" { // failed before or after talking to the CA
			s.err = describe(err)
			m.log.Warn("getting a certificate failed", "host", host, "err", err)
		}
		m.mu.Unlock()
		if _, ok := a.valid(host); ok {
			return // certmagic retries the renewals of what it has cached
		}
		// It would do so for an expired one too, on top of this loop.
		a.cache.RemoveManaged([]certmagic.SubjectIssuer{{Subject: host}})
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.tune.retry[min(n, len(m.tune.retry)-1)]):
		}
	}
}

// Retry implements ports.Certs.
func (m *Manager) Retry(_ context.Context, domainID int64) error {
	snap := m.o.Engine.Snapshot()
	d := snap.Domain(domainID)
	if d == nil {
		return store.ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return m.ctx.Err()
	}
	for _, h := range hosts(snap, d) {
		if s := m.sites[h]; s != nil && s.issue && !s.issuing {
			s.cancel()
			m.start(h, true)
		}
	}
	return nil
}

// Status implements ports.Certs.
func (m *Manager) Status(d *model.Domain, hosts []string) []model.CertStatus {
	v := m.view.Load()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.CertStatus, len(hosts))
	for i, h := range hosts {
		out[i] = m.status(v, d, h)
	}
	return out
}

func (m *Manager) status(v *view, d *model.Domain, host string) model.CertStatus {
	st := model.CertStatus{Host: host, State: "none"}
	fill := func(state string, c *tls.Certificate) {
		st.State, st.NotAfter, st.Issuer = state, c.Leaf.NotAfter.Unix(), c.Leaf.Issuer.CommonName
		if o := c.Leaf.Issuer.Organization; len(o) > 0 {
			st.Issuer = o[0]
		}
	}
	switch d.TLSMode {
	case model.TLSOff:
		st.State = "off"
		return st
	case model.TLSCustom:
		if c := v.custom[host]; c != nil {
			fill("custom", c)
		}
		return st
	}
	s := m.sites[host]
	if s != nil {
		st.LastError = s.err
	}
	if c, ok := v.find(host); ok {
		fill("valid", &c.Certificate)
		return st
	}
	switch {
	case s == nil:
	case s.issue && s.err != "" && !s.issuing:
		st.State = "failed"
	case s.issue:
		st.State = "issuing"
	case d.Enabled:
		st.State = "waiting_dns"
	}
	return st
}
