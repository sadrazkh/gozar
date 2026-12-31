package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/mholt/acmez/v3/acme"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/testkit"
)

const (
	hour = time.Hour
	day  = 24 * hour
)

var germany = netip.MustParseAddr("88.198.0.1")

// authorityCert signs the certificates of tests.
type authorityCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newRoot(t *testing.T, name string) *authorityCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &authorityCert{key: key, cert: &x509.Certificate{SerialNumber: big.NewInt(1),
		Subject: pkix.Name{Organization: []string{name}}, IsCA: true, BasicConstraintsValid: true}}
}

func (r *authorityCert) sign(pub any, hosts []string, from, to time.Time) []byte {
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: serial, DNSNames: hosts, NotBefore: from, NotAfter: to}, r.cert, pub, r.key)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// pair makes a certificate as a customer would upload it.
func (r *authorityCert) pair(t *testing.T, from, to time.Time, hosts ...string) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(r.sign(key.Public(), hosts, from, to)), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

// fakeCA issues whatever order says.
type fakeCA struct {
	key   string
	root  *authorityCert
	order func(ctx context.Context, n int) (from, to time.Time, err error) // n counts the CA's orders from 1

	mu    sync.Mutex
	hosts []string
	email string
}

func (c *fakeCA) IssuerKey() string { return c.key }

func (c *fakeCA) PreCheck(_ context.Context, _ []string, interactive bool) error {
	if interactive {
		return errors.New("asked a question on the terminal")
	}
	return nil
}

func (c *fakeCA) GetRenewalInfo(context.Context, certmagic.Certificate) (acme.RenewalInfo, error) {
	return acme.RenewalInfo{}, errors.New("not supported")
}

func (c *fakeCA) Issue(ctx context.Context, csr *x509.CertificateRequest) (*certmagic.IssuedCertificate, error) {
	c.mu.Lock()
	c.hosts = append(c.hosts, csr.DNSNames[0])
	n := len(c.hosts)
	c.mu.Unlock()
	from, to := time.Now().Add(-hour), time.Now().Add(90*day)
	if c.order != nil {
		var err error
		if from, to, err = c.order(ctx, n); err != nil || ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
	}
	return &certmagic.IssuedCertificate{Certificate: c.root.sign(csr.PublicKey, csr.DNSNames, from, to)}, nil
}

// wait keeps an order open until hold is closed or the order is given up.
func wait(ctx context.Context, hold chan struct{}) {
	select {
	case <-hold:
	case <-ctx.Done():
	}
}

func (c *fakeCA) orders() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.hosts)
}

type fixture struct {
	*testkit.Kit
	*Manager
	t             *testing.T
	dir           string
	prod, staging *fakeCA
	mu            sync.Mutex
	away          map[string]bool // hosts whose DNS points elsewhere
	tune          tuning
}

func setup(t *testing.T, edit func(*model.Settings)) *fixture {
	t.Helper()
	t.Parallel()
	f := &fixture{Kit: testkit.New(t, edit), t: t, dir: t.TempDir(), away: map[string]bool{},
		prod:    &fakeCA{key: "prod", root: newRoot(t, "Real CA")},
		staging: &fakeCA{key: "staging", root: newRoot(t, "Test CA")},
	}
	f.tune = tuning{retry: []time.Duration{hour}, renewEvery: hour,
		newCA: func(_ *certmagic.Config, staging bool, email string) ca {
			c := f.prod
			if staging {
				c = f.staging
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			c.email = email
			return c
		}}
	return f
}

// start runs a manager on f.dir, stopping the one before.
func (f *fixture) start() {
	f.t.Helper()
	if f.Manager != nil {
		f.Manager.Close()
	}
	m, err := newManager(Options{Dir: f.dir, Engine: f.Engine, Log: slog.New(slog.DiscardHandler),
		HostOK: func(_ int64, h string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return !f.away[h]
		}}, f.tune)
	if err != nil {
		f.t.Fatal(err)
	}
	f.Manager = m
	f.t.Cleanup(func() {
		if f.Manager == m {
			m.Close()
		}
	})
	f.OnReload(func(*engine.Snapshot) { _ = m.Sync(context.Background()) })
}

func (f *fixture) point(host string, here bool) {
	f.t.Helper()
	f.mu.Lock()
	f.away[host] = !here
	f.mu.Unlock()
	if err := f.Sync(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) settings(edit func(*model.Settings)) {
	f.t.Helper()
	s := f.Snapshot().Settings
	edit(&s)
	if err := f.Store.SaveSettings(context.Background(), s); err != nil {
		f.t.Fatal(err)
	}
	if err := f.Reload(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) status(id int64, host string) model.CertStatus {
	return f.Status(&f.Snapshot().Domain(id).Domain, []string{host})[0]
}

func (f *fixture) waitState(id int64, host, state string) model.CertStatus {
	f.t.Helper()
	eventually(f.t, host+" is "+state, func() bool { return f.status(id, host).State == state })
	return f.status(id, host)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

// handshake returns the certificate a visitor gets.
func handshake(cfg *tls.Config, sni string, protos ...string) (*x509.Certificate, error) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		s := tls.Server(server, cfg)
		_ = s.Handshake()
		s.Close()
	}()
	c := tls.Client(client, &tls.Config{ServerName: sni, InsecureSkipVerify: true, NextProtos: protos})
	if err := c.Handshake(); err != nil {
		return nil, err
	}
	return c.ConnectionState().PeerCertificates[0], nil
}

func (f *fixture) servedBy(host string) string {
	f.t.Helper()
	c, err := handshake(f.TLSConfig(), host)
	if err != nil {
		return ""
	}
	if err := c.VerifyHostname(host); err != nil {
		f.t.Fatal(err)
	}
	return c.Issuer.Organization[0]
}

// ---- when certificates are requested

func geoDomain(d *model.Domain) {
	d.Mode = model.ModeNS
	d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"IR"}, Unknown: model.UnknownDirect}
}

func TestValidatorsReachTheEdgeOnlyDuringAnOrder(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(geoDomain)
	edge := func() bool { return f.DecideDNS(f.Snapshot().Domain(d.ID), germany).Edge }

	var during []bool
	hold := make(chan struct{})
	f.prod.order = func(ctx context.Context, n int) (time.Time, time.Time, error) {
		during = append(during, edge())
		now := time.Now()
		switch n {
		case 1:
			return now, now, errors.New("validation failed")
		case 2:
			return now.Add(-hour), now.Add(time.Minute), nil // due for renewal at once
		}
		wait(ctx, hold)
		return now.Add(-hour), now.Add(90 * day), nil
	}
	f.tune.renewEvery = 50 * time.Millisecond
	f.start()

	st := f.waitState(d.ID, "example.com", "failed")
	if edge() {
		t.Error("visitors abroad still sent to the edge while waiting to retry")
	}
	if st.LastError != "validation failed" {
		t.Errorf("LastError = %q", st.LastError)
	}

	if err := f.Retry(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the scheduled renewal starts", func() bool { return len(f.prod.orders()) == 3 })
	if !edge() {
		t.Error("validators of a renewal sent to the origin")
	}
	close(hold)
	eventually(t, "the renewal is served", func() bool {
		return f.status(d.ID, "example.com").NotAfter > time.Now().Add(80*day).Unix()
	})
	if edge() {
		t.Error("visitors abroad still sent to the edge after the renewal")
	}
	if !slices.Equal(during, []bool{true, true, true}) {
		t.Errorf("DNS during the orders sent validators to the edge: %v", during)
	}
}

func TestNothingIsRequestedForHostsPointingElsewhere(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(func(d *model.Domain) { d.Aliases = []string{"www.example.com"} })
	f.away["www.example.com"] = true
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	if st := f.status(d.ID, "www.example.com"); st.State != "waiting_dns" {
		t.Errorf("state = %s", st.State)
	}
	if got := f.prod.orders(); !slices.Equal(got, []string{"example.com"}) {
		t.Fatalf("orders = %v", got)
	}

	f.point("www.example.com", true)
	f.waitState(d.ID, "www.example.com", "valid")

	// Moving away stops requests but not the service for late visitors.
	f.point("www.example.com", false)
	if f.servedBy("www.example.com") != "Real CA" {
		t.Error("certificate dropped although visitors still arrive")
	}
	if n := len(f.prod.orders()); n != 2 {
		t.Errorf("%d orders, want 2", n)
	}
}

func TestRenewalsStopWhenDNSMovedAway(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.prod.order = func(ctx context.Context, _ int) (time.Time, time.Time, error) {
		return time.Now().Add(-hour), time.Now().Add(time.Minute), nil
	}
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	f.point("example.com", false)
	if err := f.Manager.prod.cfg.RenewCertSync(context.Background(), "example.com", true); !errors.Is(err, errNotAllowed) {
		t.Errorf("err = %v", err)
	}
	if n := len(f.prod.orders()); n != 1 {
		t.Errorf("%d orders, want 1", n)
	}
}

func TestDisabledDomainsAreServedButNotRequested(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	f.Update(d.ID, func(d *model.Domain) { d.Enabled = false; d.Aliases = []string{"new.example.com"} })
	if f.servedBy("example.com") == "" {
		t.Error("disabling cut off visitors who still have to be sent to the origin")
	}
	if st := f.status(d.ID, "new.example.com"); st.State != "none" || len(f.prod.orders()) != 1 {
		t.Errorf("state = %s, orders = %v", st.State, f.prod.orders())
	}
}

func TestFailedRenewalKeepsTheValidCertificate(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.prod.order = func(ctx context.Context, n int) (time.Time, time.Time, error) {
		if n > 1 {
			return time.Time{}, time.Time{}, acme.Problem{Type: acme.ProblemTypeNamespace + "unauthorized", Detail: "wrong answer"}
		}
		return time.Now().Add(-hour), time.Now().Add(time.Minute), nil
	}
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	if err := f.Retry(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the renewal failed", func() bool { return f.status(d.ID, "example.com").LastError != "" })
	if st := f.status(d.ID, "example.com"); st.State != "valid" || st.LastError != "unauthorized: wrong answer" {
		t.Errorf("status = %+v", st)
	}
	if f.servedBy("example.com") == "" {
		t.Error("not served any more")
	}
}

func TestFirstCertificateIsRetriedOnSchedule(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.tune.retry = []time.Duration{time.Millisecond}
	f.prod.order = func(ctx context.Context, n int) (time.Time, time.Time, error) {
		if n < 4 {
			return time.Time{}, time.Time{}, errors.New("try later")
		}
		return time.Now(), time.Now().Add(90 * day), nil
	}
	f.start()
	if st := f.waitState(d.ID, "example.com", "valid"); st.LastError != "" || st.Issuer != "Real CA" {
		t.Errorf("status = %+v", st)
	}
}

func TestSyncIsIdempotent(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	hold := make(chan struct{})
	f.prod.order = func(ctx context.Context, _ int) (time.Time, time.Time, error) {
		wait(ctx, hold)
		return time.Now(), time.Now().Add(90 * day), nil
	}
	f.start()
	f.waitState(d.ID, "example.com", "issuing")
	eventually(t, "the order started", func() bool { return len(f.prod.orders()) == 1 })
	for range 5 {
		f.settings(func(s *model.Settings) { s.SupportText += "x" })
		if err := f.Retry(context.Background(), d.ID); err != nil {
			t.Fatal(err)
		}
	}
	close(hold)
	f.waitState(d.ID, "example.com", "valid")
	if n := len(f.prod.orders()); n != 1 {
		t.Errorf("%d orders for one certificate", n)
	}
}

// ---- what is served

func TestHandshakesForUnknownNamesFailWithoutAnOrder(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	for _, name := range []string{"stranger.net", "sub.example.com", "", "example.com.evil.net"} {
		_, err := handshake(f.TLSConfig(), name)
		if err == nil || !strings.Contains(err.Error(), "unrecognized name") {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, err := handshake(f.TLSConfig(), "example.com", acmeTLS); err == nil {
		t.Error("a TLS-ALPN challenge we did not start was answered")
	}
	if n := len(f.prod.orders()); n != 1 {
		t.Errorf("handshakes caused %d orders", n-1)
	}
}

func TestStoredCertificatesAreServedRightAfterARestart(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	f.away["example.com"] = true // the DNS checks have not run yet
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	if n := len(f.prod.orders()); n != 1 {
		t.Errorf("%d orders, want 1", n)
	}
}

func TestDeletedAndSwitchedOffDomainsAreNotServed(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	other := f.Add(func(d *model.Domain) { d.Name = "other.org" })
	f.start()
	f.waitState(d.ID, "example.com", "valid")
	f.waitState(other.ID, "other.org", "valid")
	f.Update(d.ID, func(d *model.Domain) { d.TLSMode = model.TLSOff })
	if err := f.Store.DeleteDomain(context.Background(), other.ID); err != nil {
		t.Fatal(err)
	}
	f.settings(func(*model.Settings) {})
	if st := f.status(d.ID, "example.com"); st.State != "off" {
		t.Errorf("state = %s", st.State)
	}
	if f.servedBy("example.com") != "" || f.servedBy("other.org") != "" {
		t.Error("still served")
	}
}

func TestUploadedCertificatesAreServedForTheHostsTheyCover(t *testing.T) {
	f := setup(t, nil)
	custom := newRoot(t, "Bought CA")
	d := f.Add(func(d *model.Domain) {
		d.TLSMode = model.TLSCustom
		d.Aliases = []string{"www.example.com", "example.net"}
	})
	save := func(from, to time.Time) {
		c := model.CustomCert{DomainID: d.ID, NotAfter: to.Unix()}
		c.CertPEM, c.KeyPEM = custom.pair(t, from, to, "example.com", "*.example.com")
		if err := f.Store.SaveCustomCert(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	first, second := time.Now().Add(10*day).Truncate(time.Second), time.Now().Add(20*day).Truncate(time.Second)
	save(time.Now().Add(-day), first)
	f.start()
	if f.servedBy("example.com") != "Bought CA" || f.servedBy("www.example.com") != "Bought CA" {
		t.Error("covered hosts not served")
	}
	if f.servedBy("example.net") != "" || f.status(d.ID, "example.net").State != "none" {
		t.Error("served for a host it does not cover")
	}
	if st := f.status(d.ID, "www.example.com"); st.State != "custom" || st.NotAfter != first.Unix() || st.Issuer != "Bought CA" {
		t.Errorf("status = %+v", st)
	}

	save(time.Now().Add(-day), second)
	f.settings(func(*model.Settings) {})
	if st := f.status(d.ID, "example.com"); st.NotAfter != second.Unix() {
		t.Error("a replacement is not picked up")
	}
	if n := len(f.prod.orders()); n != 0 {
		t.Errorf("%d orders", n)
	}
}

// ---- settings

func TestStagingNeverReplacesRealCertificates(t *testing.T) {
	f := setup(t, func(s *model.Settings) { s.ACMEEmail = "one@test.net" })
	d := f.Add(nil)
	f.start()
	f.waitState(d.ID, "example.com", "valid")

	f.settings(func(s *model.Settings) { s.ACMEStaging, s.ACMEEmail = true, "two@test.net" })
	fresh := f.Add(func(d *model.Domain) { d.Name = "fresh.org" })
	if st := f.waitState(fresh.ID, "fresh.org", "valid"); st.Issuer != "Test CA" {
		t.Errorf("issuer = %s", st.Issuer)
	}
	if f.staging.email != "two@test.net" || f.prod.email != "two@test.net" {
		t.Errorf("emails: %s, %s", f.staging.email, f.prod.email)
	}
	if by := f.servedBy("example.com"); by != "Real CA" {
		t.Errorf("a working domain got the certificate of %q", by)
	}
	f.start()
	if st := f.waitState(d.ID, "example.com", "valid"); st.Issuer != "Real CA" {
		t.Errorf("after a restart the issuer is %s", st.Issuer)
	}
	if got := f.staging.orders(); !slices.Equal(got, []string{"fresh.org"}) {
		t.Errorf("staging orders = %v", got)
	}

	f.settings(func(s *model.Settings) { s.ACMEStaging = false })
	eventually(t, "the test certificate is replaced", func() bool { return f.servedBy("fresh.org") == "Real CA" })
	if got := f.prod.orders(); !slices.Equal(got, []string{"example.com", "fresh.org"}) {
		t.Errorf("production orders = %v", got)
	}
}

func TestPanelIsReachableBeforeAndAfterItHasAName(t *testing.T) {
	f := setup(t, nil)
	f.start()
	byIP, err := handshake(f.PanelTLSConfig(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"localhost", "198.51.100.1", "2001:db8::1", "127.0.0.1"} {
		if err := byIP.VerifyHostname(name); err != nil {
			t.Error(err)
		}
	}
	f.start()
	if again, _ := handshake(f.PanelTLSConfig(), ""); !again.Equal(byIP) {
		t.Error("a restart changed the certificate the admin's browser knows")
	}

	hold := make(chan struct{})
	f.prod.order = func(ctx context.Context, _ int) (time.Time, time.Time, error) {
		wait(ctx, hold)
		return time.Now(), time.Now().Add(90 * day), nil
	}
	f.mu.Lock()
	f.away["panel.test.net"] = true
	f.mu.Unlock()
	f.settings(func(s *model.Settings) { s.PanelHost = "panel.test.net" })
	if c, err := handshake(f.PanelTLSConfig(), ""); err != nil || !c.Equal(byIP) {
		t.Errorf("naming the panel cut off the browser that did it: %v", err)
	}
	if got := f.prod.orders(); len(got) != 0 {
		t.Errorf("ordered %v before the name exists", got)
	}
	f.start()
	c, err := handshake(f.PanelTLSConfig(), "panel.test.net")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.VerifyHostname("panel.test.net"); err != nil || c.Subject.CommonName != "Gozar panel" {
		t.Errorf("after a restart: %v, %v", c.Subject, err)
	}
	f.mu.Lock()
	delete(f.away, "panel.test.net")
	f.mu.Unlock()
	if err := f.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(hold)
	eventually(t, "the panel has a real certificate", func() bool {
		c, err := handshake(f.PanelTLSConfig(), "panel.test.net")
		return err == nil && c.Issuer.Organization != nil && f.servedBy("panel.test.net") == "Real CA"
	})
	if c, _ := handshake(f.PanelTLSConfig(), ""); c.Subject.CommonName != "Gozar panel" {
		t.Error("by address the panel presents a certificate for its name")
	}
}

// ---- uploads

func TestParseCustomNamesTheProblem(t *testing.T) {
	t.Parallel()
	now := time.Now()
	root := newRoot(t, "Bought CA")
	good, goodKey := root.pair(t, now.Add(-day), now.Add(day), "example.com")
	_, otherKey := root.pair(t, now.Add(-day), now.Add(day), "example.com")
	old, oldKey := root.pair(t, now.Add(-2*day), now.Add(-day), "example.com")
	wild, wildKey := root.pair(t, now.Add(-day), now.Add(day), "*.example.com")
	hosts := []string{"example.com", "www.example.com"}
	for _, c := range []struct{ name, cert, key, want string }{
		{"usable, alias not covered", good, "junk\n-----BEGIN EC PARAMETERS-----\nBggqhkjOPQMBBw==\n-----END EC PARAMETERS-----\n" + goodKey, ""},
		{"chain", good + wild, goodKey, ""},
		{"no pem", "hello", goodKey, "invalid"},
		{"key in the certificate field", goodKey, goodKey, "invalid"},
		{"no key", good, "", "invalid"},
		{"key of another certificate", good, otherKey, "key_mismatch"},
		{"expired", old, oldKey, "expired"},
		{"covers aliases only", wild, wildKey, "wrong_host"},
	} {
		at, got := ParseCustom(c.cert, c.key, hosts, now)
		if got != c.want || (at != 0) != (c.want == "") {
			t.Errorf("%s: %q, %d", c.name, got, at)
		}
	}
}
