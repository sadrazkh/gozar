package edge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gozar/internal/cache"
	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/testkit"
)

// ---- helpers

// rig is a running edge on loopback in front of a test origin.
type rig struct {
	*testkit.Kit
	t           testing.TB
	s           *Server
	http, https string // listen addresses
	stop        func() // ends Serve and waits for it
}

type rigOptions struct {
	settings func(*model.Settings)
	cache    bool
	panel    http.Handler
	acme     func(http.Handler) http.Handler
	timeouts timeouts
}

func newRig(t testing.TB, o rigOptions) *rig {
	t.Helper()
	k := testkit.New(t, o.settings)
	k.Geo.Set("127.0.0.1", "IR")
	opts := Options{Engine: k.Engine, Log: slog.New(slog.DiscardHandler), Panel: o.panel, ACME: o.acme,
		TLS: &tls.Config{Certificates: []tls.Certificate{testCert(t)}}}
	if o.cache {
		c, err := cache.New(t.TempDir(), opts.Log)
		if err != nil {
			t.Fatal(err)
		}
		c.SetMax(64 << 20)
		opts.Cache = c
	}
	s := New(opts)
	s.timeouts.drain = 2 * time.Second
	if o.timeouts.stall > 0 {
		s.timeouts.stall = o.timeouts.stall
	}
	if o.timeouts.idle > 0 {
		s.timeouts.idle = o.timeouts.idle
	}
	plain, secure := listen(t), listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, plain, secure) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	t.Cleanup(stop)
	return &rig{Kit: k, t: t, s: s, http: plain.Addr().String(), https: secure.Addr().String(), stop: stop}
}

func listen(t testing.TB) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

var testCert = func() func(testing.TB) tls.Certificate {
	make := sync.OnceValues(func() (tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, err
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
			NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"example.com"}}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
	})
	return func(t testing.TB) tls.Certificate {
		c, err := make()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
}()

func originAt(rawURL string) model.Origin {
	u, _ := url.Parse(rawURL)
	port, _ := strconv.Atoi(u.Port())
	return model.Origin{Addr: u.Hostname(), Port: port}
}

func origin(t testing.TB, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// add creates a domain in front of an origin.
func (g *rig) add(originURL string, edit func(*model.Domain)) *engine.DomainState {
	g.t.Helper()
	return g.Add(func(d *model.Domain) {
		d.Origins = []model.Origin{originAt(originURL)}
		if edit != nil {
			edit(d)
		}
	})
}

// client sends requests for any host to the edge.
func (g *rig) client(sni string) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			to := g.http
			if strings.HasSuffix(addr, ":443") {
				to = g.https
			}
			return new(net.Dialer).DialContext(ctx, "tcp", to)
		},
		TLSClientConfig:    &tls.Config{InsecureSkipVerify: true, ServerName: sni},
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
	}
	g.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type answer struct {
	*http.Response
	body string
}

func do(t testing.TB, c *http.Client, r *http.Request) answer {
	t.Helper()
	res, err := c.Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", r.Method, r.URL, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the body: %v", r.Method, r.URL, err)
	}
	return answer{res, string(b)}
}

func req(method, url string, header ...string) *http.Request {
	r, err := http.NewRequest(method, url, nil)
	if err != nil {
		panic(err)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Add(header[i], header[i+1])
	}
	return r
}

func (g *rig) get(url string, header ...string) answer {
	g.t.Helper()
	return do(g.t, g.client(""), req("GET", url, header...))
}

// raw sends bytes and returns the parsed answer.
func (g *rig) raw(request string) *http.Response {
	g.t.Helper()
	c := g.dial()
	io.WriteString(c, request)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		g.t.Fatalf("%q: %v", request, err)
	}
	return res
}

func (g *rig) dial() net.Conn {
	g.t.Helper()
	c, err := net.Dial("tcp", g.http)
	if err != nil {
		g.t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	g.t.Cleanup(func() { c.Close() })
	return c
}

func wantStatus(t testing.TB, a *http.Response, want int) {
	t.Helper()
	if a.StatusCode != want {
		t.Fatalf("status = %d, want %d", a.StatusCode, want)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// lastLog waits for the n-th request to be logged and returns it.
func lastLog(t *testing.T, d *engine.DomainState, n int) model.RequestLog {
	t.Helper()
	eventually(t, fmt.Sprintf("%d logged requests", n), func() bool { return len(d.Recent()) >= n })
	return d.Recent()[0]
}

// near fails unless got is want or a little more.
func near(t *testing.T, what string, got, want, slack int64) {
	t.Helper()
	if got < want-slack || got > want+slack {
		t.Errorf("%s = %d, want %d (±%d)", what, got, want, slack)
	}
}

// ---- who is served

func TestUnknownHostsAreNeverProxied(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	o := origin(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	g := newRig(t, rigOptions{})
	g.add(o.URL, nil)
	foreign := strings.TrimPrefix(o.URL, "http://")

	for name, r := range map[string]string{
		"other host":            "GET / HTTP/1.1\r\nHost: other.com\r\n\r\n",
		"address as host":       "GET / HTTP/1.1\r\nHost: " + foreign + "\r\n\r\n",
		"no host":               "GET / HTTP/1.0\r\n\r\n",
		"absolute form":         "GET http://" + foreign + "/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"connect":               "CONNECT " + foreign + " HTTP/1.1\r\nHost: " + foreign + "\r\n\r\n",
		"connect to own domain": "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"opaque target":         "GET http:foo HTTP/1.1\r\nHost: example.com\r\n\r\n",
	} {
		if res := g.raw(r); res.StatusCode != http.StatusMisdirectedRequest {
			t.Errorf("%s: status %d, want 421", name, res.StatusCode)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d requests reached the origin", n)
	}
	for _, r := range []string{
		"GET / HTTP/1.1\r\nHost: EXAMPLE.com.:8080\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: ignored.com\r\n\r\n",
	} {
		if res := g.raw(r); res.StatusCode != http.StatusOK {
			t.Errorf("%q: status %d, want 200", r, res.StatusCode)
		}
	}
}

func TestSNIAndHostMustBelongToTheSameDomain(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Host) })
	panel := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "panel") })
	g := newRig(t, rigOptions{panel: panel, settings: func(s *model.Settings) { s.PanelHost = "panel.test.net" }})
	g.add(o.URL, func(d *model.Domain) { d.Aliases = []string{"www.example.com"} })
	g.add(o.URL, func(d *model.Domain) { d.Name = "other.com" })

	for _, c := range []struct {
		sni, host string
		want      int
	}{
		{"example.com", "example.com", 200},
		{"www.example.com", "example.com", 200},
		{"example.com", "other.com", 421},
		{"unknown.com", "example.com", 421},
		{"example.com", "panel.test.net", 421},
		{"panel.test.net", "example.com", 421},
		{"panel.test.net", "panel.test.net", 200},
	} {
		a := do(t, g.client(c.sni), req("GET", "https://"+c.host+"/"))
		if a.StatusCode != c.want {
			t.Errorf("SNI %s, Host %s: status %d, want %d", c.sni, c.host, a.StatusCode, c.want)
		}
	}
	// A client that sends no SNI at all.
	c, err := tls.Dial("tcp", g.https, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, res, 421)
}

func TestPanelIsServedOverHTTPSOnly(t *testing.T) {
	t.Parallel()
	panel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		fmt.Fprintf(w, "panel %s %v", b, err)
	})
	g := newRig(t, rigOptions{panel: panel, settings: func(s *model.Settings) { s.PanelHost = "panel.test.net" }})
	r, _ := http.NewRequest("POST", "https://panel.test.net/api", strings.NewReader("hi"))
	if a := do(t, g.client(""), r); a.body != "panel hi <nil>" {
		t.Errorf("body = %q", a.body)
	}
	a := g.get("http://panel.test.net/x?y=1")
	if loc := a.Header.Get("Location"); a.StatusCode != 308 || loc != "https://panel.test.net/x?y=1" {
		t.Errorf("plain HTTP: %d %q, want a redirect to HTTPS", a.StatusCode, loc)
	}
}

func TestDecisionsOfTheEngineAreCarriedOut(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "origin") })
	acme := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == acmePrefix+"ours" {
				io.WriteString(w, "token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	g := newRig(t, rigOptions{acme: acme})
	g.add(o.URL, func(d *model.Domain) { d.ForceHTTPS = true })
	g.add(o.URL, func(d *model.Domain) {
		d.Name, d.DirectHost = "geo.com", "direct.geo.com"
		d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"DE"}, EdgeAction: model.EdgeActionRedirect}
	})
	g.add(o.URL, func(d *model.Domain) {
		d.Name = "region.com"
		d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"DE"}, EdgeAction: model.EdgeActionBlock}
	})
	g.add(o.URL, func(d *model.Domain) { d.Name = "denied.com"; d.Limits.BlockedCIDRs = []string{"127.0.0.0/8"} })
	g.add(o.URL, func(d *model.Domain) { d.Name = "ended.com"; d.ExpiresAt = 1; d.Quota.Action = model.OverBlock })

	for _, c := range []struct {
		url      string
		status   int
		location string
	}{
		{"http://example.com/a%20b?q=1&r=%zz", 308, "https://example.com/a%20b?q=1&r=%zz"},
		{"http://example.com" + acmePrefix + "ours", 200, ""},
		{"http://example.com" + acmePrefix + "of-the-origin", 200, ""},
		{"https://example.com/", 200, ""},
		{"http://geo.com//x/?q=;", 307, "http://direct.geo.com//x/?q=;"},
		{"https://geo.com/", 307, "https://direct.geo.com/"},
		{"http://region.com/", 403, ""},
		{"http://denied.com/", 403, ""},
		{"http://ended.com/", 503, ""},
	} {
		u, err := url.Parse(c.url)
		if err != nil {
			t.Fatal(err)
		}
		a := do(t, g.client(""), &http.Request{Method: "GET", URL: u, Host: u.Host, Header: http.Header{}})
		if a.StatusCode != c.status || a.Header.Get("Location") != c.location {
			t.Errorf("%s: %d %q, want %d %q", c.url, a.StatusCode, a.Header.Get("Location"), c.status, c.location)
		}
		if a.StatusCode != 200 && a.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: a decision that may change is cacheable", c.url)
		}
	}
}

func TestPagesFollowTheVisitor(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{settings: func(s *model.Settings) {
		s.BrandName, s.SupportText = "A<b>CDN", "Call <script>alert(1)</script>"
	}})
	d := g.add("http://127.0.0.1:1", func(d *model.Domain) { d.ExpiresAt = 1; d.Quota.Action = model.OverBlock })

	fa := g.get("http://example.com/", "Accept", "text/html", "Accept-Language", "fa-IR,fa;q=0.9,en;q=0.8")
	if !strings.Contains(fa.body, `lang="fa" dir="rtl"`) || !strings.Contains(fa.body, "موقتاً") {
		t.Errorf("Persian page:\n%s", fa.body)
	}
	en := g.get("http://example.com/", "Accept", "text/html", "Accept-Language", "de,en-US;q=0.7,fa;q=0.3")
	if !strings.Contains(en.body, `lang="en" dir="ltr"`) || !strings.Contains(en.body, "A&lt;b&gt;CDN") || strings.Contains(en.body, "<script>") {
		t.Errorf("English page:\n%s", en.body)
	}
	if def := g.get("http://example.com/", "Accept", "text/html", "Accept-Language", "de"); !strings.Contains(def.body, `lang="fa"`) {
		t.Error("the default language is not used")
	}
	var js struct {
		Error struct{ Code, Message string }
	}
	a := g.get("http://example.com/", "Accept", "application/json")
	if err := json.Unmarshal([]byte(a.body), &js); err != nil || js.Error.Code != "unavailable" {
		t.Errorf("JSON answer %q: %v", a.body, err)
	}
	if a := g.get("http://example.com/"); strings.Contains(a.body, "<html") {
		t.Error("curl gets HTML")
	}
	head := do(t, g.client(""), req("HEAD", "http://example.com/", "Accept", "text/html"))
	if head.StatusCode != 503 || head.body != "" {
		t.Errorf("HEAD: %d %q", head.StatusCode, head.body)
	}
	if u := d.Usage(); u.BytesOut < int64(len(fa.body)+len(en.body)) {
		t.Errorf("counted %d bytes, pages are not free", u.BytesOut)
	}
	if l := lastLog(t, d, 6); l.Action != "block" || l.Reason != engine.ReasonExpired || l.Status != 503 {
		t.Errorf("log = %+v", l)
	}
}

func TestEveryPageRenders(t *testing.T) {
	t.Parallel()
	s := model.DefaultSettings()
	for lang, texts := range pageTexts {
		if len(texts) != 8 {
			t.Errorf("%s has %d pages, want 8", lang, len(texts))
		}
		for kind, text := range texts {
			w := httptest.NewRecorder()
			writePage(w, req("GET", "/", "Accept", "text/html", "Accept-Language", lang), &s, "example.com", 503, kind)
			if b := w.Body.String(); !strings.Contains(b, "</html>") || !strings.Contains(b, "<title>") || text.title == "" || text.text == "" {
				t.Errorf("%s/%s:\n%s", lang, kind, b)
			}
		}
	}
}

// ---- what the origin sees

func TestOriginSeesTheRealVisitorOnly(t *testing.T) {
	t.Parallel()
	seen := make(chan *http.Request, 1)
	o := origin(t, func(_ http.ResponseWriter, r *http.Request) { seen <- r })
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, nil)

	res := g.raw("GET /p%2Fq;x?a=1;b=%zz HTTP/1.1\r\nHost: example.com:81\r\n" +
		"X-Forwarded-For: 6.6.6.6\r\nForwarded: for=6.6.6.6\r\nX-Real-IP: 6.6.6.6\r\nX-Forwarded-Proto: https\r\n" +
		"X-Forwarded-Host: evil.com\r\nX-Forwarded-Prefix: //evil.com\r\nX-Original-Host: evil.com\r\nCF-Connecting-IP: 6.6.6.6\r\nX-Visitor-Country: DE\r\n" +
		"Connection: X-Real-IP, X-Forwarded-For\r\nCookie: a=b\r\n\r\n")
	wantStatus(t, res, 200)
	r := <-seen
	for k, want := range map[string]string{
		"X-Forwarded-For": "127.0.0.1", "X-Real-Ip": "127.0.0.1", "X-Forwarded-Proto": "http", "X-Forwarded-Host": "example.com",
		"X-Visitor-Country": "IR", "Forwarded": "", "X-Forwarded-Prefix": "", "X-Original-Host": "", "Cf-Connecting-Ip": "", "Cookie": "a=b", "User-Agent": "", "Via": "",
	} {
		if got := strings.Join(r.Header.Values(k), "|"); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if r.Host != "example.com" || r.RequestURI != "/p%2Fq;x?a=1;b=%zz" {
		t.Errorf("origin got Host %q and URI %q", r.Host, r.RequestURI)
	}

	g.Update(d.ID, func(d *model.Domain) { d.OriginHost = "backend.internal.net" })
	g.get("https://example.com/")
	if r := <-seen; r.Host != "backend.internal.net" || r.Header.Get("X-Forwarded-Proto") != "https" || r.Header.Get("X-Forwarded-Host") != "example.com" {
		t.Errorf("with origin_host: Host %q, header %v", r.Host, r.Header)
	}
}

func TestResponsesArePassedOnUnchanged(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h["Content-Type"] = nil
		h.Set("Date", "Mon, 01 Jan 2024 00:00:00 GMT")
		h.Set("Server", "origin")
		h.Add("Set-Cookie", "a=1")
		h.Add("Set-Cookie", "b=2")
		h.Set("Content-Length", "6")
		switch r.URL.Path {
		case "/304":
			h.Del("Content-Length")
			w.WriteHeader(304)
		case "/206":
			h.Set("Content-Range", "bytes 0-5/10")
			w.WriteHeader(206)
			io.WriteString(w, "<html>")
		default:
			io.WriteString(w, "<html>")
		}
	})
	g := newRig(t, rigOptions{})
	g.add(o.URL, nil)
	for _, c := range []struct {
		method, path string
		status       int
		length, body string
	}{
		{"GET", "/", 200, "6", "<html>"},
		{"HEAD", "/", 200, "6", ""},
		{"GET", "/304", 304, "", ""},
		{"GET", "/206", 206, "6", "<html>"},
	} {
		for _, scheme := range []string{"http", "https"} {
			a := do(t, g.client(""), req(c.method, scheme+"://example.com"+c.path))
			_, typed := a.Header["Content-Type"]
			if a.StatusCode != c.status || a.Header.Get("Content-Length") != c.length || a.body != c.body || typed ||
				a.Header.Get("Date") != "Mon, 01 Jan 2024 00:00:00 GMT" || a.Header.Get("Server") != "origin" ||
				len(a.Header["Set-Cookie"]) != 2 {
				t.Errorf("%s %s%s: %d %v %q", c.method, scheme, c.path, a.StatusCode, a.Header, a.body)
			}
		}
	}
}

func TestExpectContinueWaitsForTheOrigin(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/no" {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		io.Copy(w, r.Body)
	})
	g := newRig(t, rigOptions{})
	g.add(o.URL, nil)
	head := "POST %s HTTP/1.1\r\nHost: example.com\r\nExpect: 100-continue\r\nContent-Length: 4\r\n\r\n"
	wantStatus(t, g.raw(fmt.Sprintf(head, "/no")), http.StatusRequestEntityTooLarge)

	c := g.dial()
	fmt.Fprintf(c, head, "/yes")
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, res, http.StatusContinue)
	io.WriteString(c, "body")
	if res, err = http.ReadResponse(br, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(res.Body); err != nil || string(b) != "body" {
		t.Errorf("%q, %v", b, err)
	}
}

func TestOriginMayRefuseALargeUploadEarly(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusRequestEntityTooLarge) })
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, nil)
	r, _ := http.NewRequest("POST", "https://example.com/", bytes.NewReader(make([]byte, 64<<20)))
	res, err := g.client("").Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	wantStatus(t, res, http.StatusRequestEntityTooLarge)
	if in := lastLog(t, d, 1); d.Usage().BytesIn > 32<<20 {
		t.Errorf("the edge kept reading: %d bytes, %+v", d.Usage().BytesIn, in)
	}
}

func TestLoopsAreDetected(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{})
	d := g.add("http://"+g.http, nil) // the edge itself
	wantStatus(t, g.get("http://example.com/").Response, http.StatusLoopDetected)
	if l := lastLog(t, d, 2); l.Status != http.StatusLoopDetected {
		t.Errorf("log = %+v", l)
	}
}

func TestHTTPSOriginGetsTheRightNameAndIsVerifiedOnlyOnRequest(t *testing.T) {
	t.Parallel()
	o := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.TLS.ServerName+" "+r.Proto)
	}))
	o.EnableHTTP2 = true
	o.StartTLS()
	t.Cleanup(o.Close)
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, func(d *model.Domain) { d.OriginScheme = "https"; d.Aliases = []string{"www.example.com"} })
	for _, host := range []string{"example.com", "www.example.com"} {
		if a := g.get("http://" + host + "/"); a.body != host+" HTTP/2.0" {
			t.Errorf("origin saw %q", a.body)
		}
	}
	g.Update(d.ID, func(d *model.Domain) { d.OriginTLSVerify = true })
	wantStatus(t, g.get("http://example.com/").Response, 502)
}

func TestUnusedOriginPoolsAreClosed(t *testing.T) {
	t.Parallel()
	o := origin(t, func(http.ResponseWriter, *http.Request) {})
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, nil)
	pools := func() int {
		g.s.origins.mu.Lock()
		defer g.s.origins.mu.Unlock()
		return len(g.s.origins.pools)
	}
	g.get("http://example.com/")
	g.Update(d.ID, func(d *model.Domain) { d.Note = "unrelated" })
	if n := pools(); n != 1 {
		t.Errorf("%d pools after an unrelated change, want 1", n)
	}
	g.Update(d.ID, func(d *model.Domain) { d.OriginScheme = "https" })
	if n := pools(); n != 0 {
		t.Errorf("%d pools after the origin scheme changed, want 0", n)
	}
}

func TestDeadOriginsAreSkippedWithoutReplayingTheBody(t *testing.T) {
	t.Parallel()
	dead := listen(t)
	dead.Close()
	var served atomic.Int64
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		io.Copy(w, r.Body)
	})
	var broken atomic.Int64
	hangup := origin(t, func(http.ResponseWriter, *http.Request) {
		broken.Add(1)
		panic(http.ErrAbortHandler)
	})
	g := newRig(t, rigOptions{})
	g.Add(func(d *model.Domain) {
		d.Origins = []model.Origin{originAt("http://" + dead.Addr().String()), {Addr: "no-such-host.invalid"}, originAt(o.URL)}
	})
	payload := strings.Repeat("payload ", 50_000)
	for range 4 {
		r, _ := http.NewRequest("POST", "http://example.com/", strings.NewReader(payload))
		if a := do(t, g.client(""), r); a.StatusCode != 200 || a.body != payload {
			t.Fatalf("status %d, %d bytes echoed, want %d", a.StatusCode, len(a.body), len(payload))
		}
	}
	if n := served.Load(); n != 4 {
		t.Errorf("origin served %d requests, want 4", n)
	}

	// An origin that took the request and then failed may have acted on it.
	g.Add(func(d *model.Domain) {
		d.Name = "once.com"
		d.Origins = []model.Origin{originAt(hangup.URL), {Addr: originAt(o.URL).Addr, Port: originAt(o.URL).Port, Backup: true}}
	})
	r, _ := http.NewRequest("POST", "http://once.com/", strings.NewReader("x"))
	wantStatus(t, do(t, g.client(""), r).Response, 502)
	if broken.Load() != 1 || served.Load() != 4 {
		t.Errorf("the request was sent again: %d + %d", broken.Load(), served.Load()-4)
	}
}

func TestPrivateOriginsAreRefusedAtDialTime(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	o := origin(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	g := newRig(t, rigOptions{settings: func(s *model.Settings) { s.AllowPrivateOrigins = false }})
	port := originAt(o.URL).Port
	// A name passes validation and then resolves to this machine.
	d := g.Add(func(d *model.Domain) { d.Origins = []model.Origin{{Addr: "localhost.localdomain", Port: port}} })
	k := keyFor(d, &g.Snapshot().Settings, "example.com")
	for addr, ok := range map[string]bool{
		"127.0.0.1:80": false, "[::1]:80": false, "10.0.0.1:80": false, "[::ffff:192.168.0.1]:80": false,
		"169.254.169.254:80": false, "198.51.100.1:80": false, "[2001:db8::1]:80": false, "9.9.9.9:80": true,
	} {
		if err := k.guard("tcp", addr, nil); (err == nil) != ok || (err != nil && !errors.Is(err, errForbiddenOrigin)) {
			t.Errorf("guard(%s) = %v, want allowed %v", addr, err, ok)
		}
	}
	k.allowPrivate = true
	if k.guard("tcp", "127.0.0.1:80", nil) != nil || k.guard("tcp", "198.51.100.1:80", nil) == nil {
		t.Error("allowing private origins must not allow the edge itself")
	}
	// The guard is really wired into the transport.
	k.allowPrivate = false
	r := req("GET", fmt.Sprintf("http://localhost:%d/", port))
	if _, err := g.s.origins.pool(k).RoundTrip(r); !errors.Is(err, errForbiddenOrigin) {
		t.Errorf("dialing localhost: %v", err)
	}
	if hits.Load() != 0 {
		t.Error("the private origin was reached")
	}
}

// ---- streaming

func TestEventStreamsAreFlushedAtOnce(t *testing.T) {
	t.Parallel()
	next := make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			<-next
		}
	})
	g := newRig(t, rigOptions{})
	g.add(o.URL, nil)
	for _, scheme := range []string{"http", "https"} {
		res, err := g.client("").Get(scheme + "://example.com/")
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(res.Body)
		for i := range 3 {
			// The origin does not go on before we have seen the event.
			if line, err := br.ReadString('\n'); err != nil || line != fmt.Sprintf("data: %d\n", i) {
				t.Fatalf("%s: event %d = %q, %v", scheme, i, line, err)
			}
			br.ReadString('\n')
			next <- struct{}{}
		}
		res.Body.Close()
	}
}

func TestTrailersPassInBothDirections(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Trailer", "Grpc-Status")
		io.WriteString(w, "sum was "+r.Trailer.Get("Checksum"))
		w.Header().Set("Grpc-Status", "0")
	})
	g := newRig(t, rigOptions{})
	g.add(o.URL, nil)
	for _, scheme := range []string{"http", "https"} {
		r, _ := http.NewRequest("POST", scheme+"://example.com/", io.MultiReader(strings.NewReader("abc")))
		r.Trailer = http.Header{"Checksum": {"42"}}
		a := do(t, g.client(""), r)
		if a.body != "sum was 42" || a.Trailer.Get("Grpc-Status") != "0" {
			t.Errorf("%s: body %q, trailer %v", scheme, a.body, a.Trailer)
		}
	}
}

func TestHTTP2BidirectionalStream(t *testing.T) {
	t.Parallel()
	o := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		buf := make([]byte, 4)
		for range 3 {
			if _, err := io.ReadFull(r.Body, buf); err != nil {
				return
			}
			w.Write(bytes.ToUpper(buf))
			w.(http.Flusher).Flush()
		}
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		// Ends although the visitor keeps its side open.
	}))
	o.EnableHTTP2 = true
	o.StartTLS()
	t.Cleanup(o.Close)
	g := newRig(t, rigOptions{})
	g.add(o.URL, func(d *model.Domain) { d.OriginScheme = "https" })

	pr, pw := io.Pipe()
	defer pw.Close()
	r, _ := http.NewRequest("POST", "https://example.com/svc/Method", pr)
	res, err := g.client("").Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 {
		t.Fatalf("visitor got %s", res.Proto)
	}
	buf := make([]byte, 4)
	for range 3 {
		pw.Write([]byte("ping"))
		if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != "PING" {
			t.Fatalf("got %q, %v", buf, err)
		}
	}
	if rest, err := io.ReadAll(res.Body); err != nil || len(rest) > 0 || res.Trailer.Get("Grpc-Status") != "0" {
		t.Errorf("end of stream: %q, %v, trailer %v", rest, err, res.Trailer)
	}
}

// ---- counting

// wireConn counts what really crosses the network.
type wireConn struct {
	net.Conn
	in, out *atomic.Int64 // as the edge sees it
}

func (c wireConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.out.Add(int64(n))
	return n, err
}

func (c wireConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.in.Add(int64(n))
	return n, err
}

func TestTrafficIsCountedAsItCrossesTheWire(t *testing.T) {
	t.Parallel()
	const size = 3 << 20
	blob := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		w.Header().Set("X-Got", strconv.FormatInt(n, 10))
		if r.URL.Path == "/down" {
			w.Header().Set("Content-Length", strconv.Itoa(size))
			w.Write(blob)
		}
	})
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, nil)
	var in, out atomic.Int64
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", g.http)
		return wireConn{conn, &in, &out}, err
	}}}

	check := func(what string, slack int64) {
		t.Helper()
		u := d.Usage()
		near(t, what+": bytes in", u.BytesIn, in.Load(), slack)
		near(t, what+": bytes out", u.BytesOut, out.Load(), slack)
	}
	do(t, c, req("GET", "http://example.com/down"))
	lastLog(t, d, 1)
	check("download", 100)

	r, _ := http.NewRequest("POST", "http://example.com/up", bytes.NewReader(blob))
	if a := do(t, c, r); a.Header.Get("X-Got") != strconv.Itoa(size) {
		t.Fatalf("origin got %s bytes", a.Header.Get("X-Got"))
	}
	lastLog(t, d, 2)
	check("upload", 200)

	for range 50 {
		do(t, c, req("GET", "http://example.com/small", "Cookie", strings.Repeat("c", 300)))
	}
	if l := lastLog(t, d, 52); l.Status != 200 || l.Method != "GET" || l.Path != "/small" || l.Country != "IR" || l.IP != "127.0.0.1" || l.Action != "proxy" {
		t.Errorf("log = %+v", l)
	}
	check("small requests", 52*60)
}

// upgradeOrigin echoes everything after a protocol switch.
func upgradeOrigin(t *testing.T) *httptest.Server {
	return origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Connection") != "Upgrade" {
			http.Error(w, "no upgrade", 400)
			return
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		io.Copy(c, rw)
	})
}

// upgrade opens an upgraded connection through the edge. early is sent along
// with the request.
func (g *rig) upgrade(early string) (net.Conn, *bufio.Reader) {
	g.t.Helper()
	c := g.dial()
	io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"+early)
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	wantStatus(g.t, res, 101)
	return c, br
}

func TestUpgradedConnectionsAreCountedBothWaysWhileOpen(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{})
	d := g.add(upgradeOrigin(t).URL, nil)
	c, br := g.upgrade("early")
	if b, err := br.Peek(5); err != nil || string(b) != "early" {
		t.Fatalf("data sent before the switch was lost: %q, %v", b, err)
	}
	br.Discard(5)
	before := d.Usage()
	const size = 2 << 20
	go c.Write(make([]byte, size))
	if _, err := io.CopyN(io.Discard, br, size); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the last write is counted", func() bool { return d.Usage().BytesOut-before.BytesOut >= size })
	u := d.Usage()
	near(t, "in", u.BytesIn-before.BytesIn, size, 0)
	near(t, "out", u.BytesOut-before.BytesOut, size, 5) // "early" may be counted after we read it
	if n := d.Rate().Conns; n != 1 {
		t.Errorf("%d open connections, want 1", n)
	}
	c.Close()
	if l := lastLog(t, d, 1); l.Status != 101 || l.Bytes < size {
		t.Errorf("log = %+v", l)
	}
	eventually(t, "the connection is closed", func() bool { return d.Rate().Conns == 0 })
}

func TestIdleUpgradedConnectionsAreClosed(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{timeouts: timeouts{idle: 300 * time.Millisecond}})
	// Only the origin talks, which must be enough to stay open.
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		for range 8 {
			io.WriteString(c, "tick")
			time.Sleep(100 * time.Millisecond)
		}
		io.Copy(io.Discard, c)
	})
	g.add(o.URL, nil)
	_, br := g.upgrade("")
	start := time.Now()
	b, _ := io.ReadAll(br)
	if len(b) != 32 {
		t.Errorf("got %d bytes, want all 32: closed too early", len(b))
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("closed after %v", took)
	}
}

func TestAnOriginThatIgnoresTheGoodbyeHoldsNothing(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{timeouts: timeouts{idle: 300 * time.Millisecond}})
	release := make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		<-release
	})
	t.Cleanup(func() { close(release) }) // before the origin waits for its handlers
	d := g.add(o.URL, nil)
	c, _ := g.upgrade("")
	c.Close()
	eventually(t, "the request ends", func() bool { return d.Rate().Conns == 0 })
}

func TestTrailersAreCounted(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Big")
		io.WriteString(w, "hi")
		w.Header().Set("X-Big", strings.Repeat("x", 3000)) // HTTP/1 clients refuse more than 4 KiB
	})
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, nil)
	g.get("http://example.com/")
	eventually(t, "the trailer counts", func() bool { return d.Used() > 3000 })
}

// ---- limits

func TestQuotaCutsOffARunningDownload(t *testing.T) {
	t.Parallel()
	const quota = 4 << 20
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		buf := make([]byte, 64<<10)
		for range 1024 { // 64 MiB
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	g := newRig(t, rigOptions{})
	for _, scheme := range []string{"http", "https"} {
		d := g.add(o.URL, func(d *model.Domain) {
			d.Name = scheme + ".com"
			d.Quota = model.QuotaPolicy{Bytes: quota, Action: model.OverBlock}
		})
		res, err := g.client("").Get(scheme + "://" + scheme + ".com/")
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err == nil {
			t.Errorf("%s: the visitor cannot tell that the download is incomplete", scheme)
		}
		if used := d.Used(); used < quota || used > quota+2*maxChunk || n > used {
			t.Errorf("%s: %d bytes used of %d, visitor got %d", scheme, used, quota, n)
		}
		if l := lastLog(t, d, 1); l.Reason != engine.ReasonQuota {
			t.Errorf("%s: log = %+v", scheme, l)
		}
		wantStatus(t, g.get(scheme+"://"+scheme+".com/").Response, 503)
	}
}

func TestQuotaCutsOffARunningUpload(t *testing.T) {
	t.Parallel()
	o := origin(t, func(_ http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) })
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, func(d *model.Domain) { d.Quota = model.QuotaPolicy{Bytes: 1 << 20, Action: model.OverBlock} })
	r, _ := http.NewRequest("POST", "http://example.com/", bytes.NewReader(make([]byte, 32<<20)))
	if res, err := g.client("").Do(r); err == nil {
		res.Body.Close()
		wantStatus(t, res, 503)
	}
	lastLog(t, d, 1)
	near(t, "used", d.Used(), 1<<20, 2*maxChunk)
}

func TestSpeedLimitIsSharedAndFollowsChanges(t *testing.T) {
	t.Parallel()
	const size = 400 << 10
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(make([]byte, size))
	})
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, func(d *model.Domain) { d.Limits.BandwidthKbps = 8000 }) // 1 MB/s
	start := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if res, err := g.client("").Get("http://example.com/"); err == nil {
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		})
	}
	wg.Wait()
	// 800 KB minus the quarter second an idle domain has saved up.
	if took := time.Since(start); took < 450*time.Millisecond || took > 1500*time.Millisecond {
		t.Errorf("two downloads took %v, want about 0.57s", took)
	}

	// 1 KB/s would take minutes. Raising the limit must free the transfer.
	g.Update(d.ID, func(d *model.Domain) { d.Limits.BandwidthKbps = 8 })
	time.AfterFunc(300*time.Millisecond, func() { g.Update(d.ID, func(d *model.Domain) { d.Limits.BandwidthKbps = 0 }) })
	start = time.Now()
	r, _ := http.NewRequest("POST", "http://example.com/", bytes.NewReader(make([]byte, size)))
	do(t, g.client(""), r)
	if took := time.Since(start); took < 250*time.Millisecond || took > 3*time.Second {
		t.Errorf("transfer finished after %v, want soon after the limit was lifted", took)
	}
}

func TestPacerNeverBlocksOnChunksLargerThanTheBurst(t *testing.T) {
	t.Parallel()
	var p pacer
	kbps := func() int64 { return 800 } // 100 KB/s, burst 25 KB
	start := time.Now()
	for range 2 {
		if err := p.wait(t.Context(), 40_000, kbps); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v", took)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := p.wait(ctx, 1<<30, func() int64 { return 1 }); err == nil {
		t.Error("waiting must end with the request")
	}
	// The bytes of the visitor who left do not hold up the next one.
	start = time.Now()
	p.wait(t.Context(), 1000, kbps)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the next transfer waited %v", took)
	}
}

func TestMaxConnsIsEnforcedAndReleased(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}, 2), make(chan struct{})
	o := origin(t, func(http.ResponseWriter, *http.Request) { entered <- struct{}{}; <-release })
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, func(d *model.Domain) { d.Limits.MaxConns = 1 })
	first := make(chan int, 1)
	go func() {
		res, err := g.client("").Get("http://example.com/")
		if err != nil {
			first <- 0
			return
		}
		res.Body.Close()
		first <- res.StatusCode
	}()
	<-entered
	wantStatus(t, g.get("http://example.com/").Response, 503)
	if l := lastLog(t, d, 1); l.Reason != reasonMaxConns {
		t.Errorf("log = %+v", l)
	}
	close(release)
	if got := <-first; got != 200 {
		t.Errorf("first request: %d", got)
	}
	eventually(t, "the slot is free again", func() bool { return d.Rate().Conns == 0 })
	wantStatus(t, g.get("http://example.com/").Response, 200)
}

func TestRateLimitPerVisitorSurvivesReloads(t *testing.T) {
	t.Parallel()
	o := origin(t, func(http.ResponseWriter, *http.Request) {})
	g := newRig(t, rigOptions{})
	d := g.add(o.URL, func(d *model.Domain) { d.Limits.RPSPerIP = 3 })
	c := g.client("")
	var got []int
	for i := range 6 {
		got = append(got, do(t, c, req("GET", "http://example.com/")).StatusCode)
		if i == 2 {
			g.Update(d.ID, func(d *model.Domain) { d.Note = "reload" })
		}
	}
	if fmt.Sprint(got[:3]) != "[200 200 200]" || got[5] != 429 {
		t.Errorf("statuses = %v", got)
	}
}

func TestRateBucketsAreBoundedAndGroupIPv6Networks(t *testing.T) {
	t.Parallel()
	var b buckets
	now := time.Now()
	a, same := netip.MustParseAddr("2001:db8:1:2::1"), netip.MustParseAddr("2001:db8:1:2:ffff::9")
	if !b.allow(clientKey(a), 1, now) || b.allow(clientKey(same), 1, now) {
		t.Error("a /64 must share one bucket")
	}
	if !b.allow(clientKey(a), 1, now.Add(time.Second)) {
		t.Error("the bucket does not refill")
	}
	for i := range maxBuckets + 5000 {
		b.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 1, now)
	}
	if n := len(b.m); n > maxBuckets {
		t.Errorf("%d buckets, limit %d", n, maxBuckets)
	}
	b.allow(clientKey(a), 1, now.Add(2*time.Minute))
	if n := len(b.m); n != 1 {
		t.Errorf("%d buckets left after two idle minutes, want 1", n)
	}
}

func TestConnectionsPerClientAreCapped(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{})
	g.add("http://127.0.0.1:1", nil)
	who := netip.MustParseAddr("127.0.0.1")
	for g.s.connect(who) {
	}
	c := g.dial()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("a connection above the limit was served")
	}
	g.s.disconnect(who)
	wantStatus(t, g.raw("GET / HTTP/1.1\r\nHost: nobody.com\r\n\r\n"), 421)
}

func TestStalledVisitorsAreDisconnected(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			io.Copy(io.Discard, r.Body)
			return
		}
		for {
			if _, err := w.Write(make([]byte, 1<<20)); err != nil {
				return
			}
		}
	})
	g := newRig(t, rigOptions{timeouts: timeouts{stall: 300 * time.Millisecond}})
	d := g.add(o.URL, func(d *model.Domain) { d.TLSMode = model.TLSOff })
	g.add(o.URL, func(d *model.Domain) { d.Name = "blocked.com"; d.Enabled = false })

	for name, request := range map[string]string{
		"takes no data":            "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"sends no body":            "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10\r\n\r\nabc",
		"sends no body, blocked":   "POST / HTTP/1.1\r\nHost: blocked.com\r\nContent-Length: 10\r\n\r\nabc",
		"sends no body, not known": "POST / HTTP/1.1\r\nHost: nobody.com\r\nContent-Length: 10\r\n\r\nabc",
	} {
		c := g.dial()
		io.WriteString(c, request)
		if name == "takes no data" {
			eventually(t, name+": the request ends", func() bool { return len(d.Recent()) > 0 })
			continue
		}
		start := time.Now()
		io.Copy(io.Discard, c)
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%s: held the connection for %v", name, took)
		}
	}
	eventually(t, "all handlers return", func() bool { return g.s.active.Load() == 0 })
}

// A long response after an upload must outlive the upload's read deadline.
func TestResponsesMayOutlastTheBodyDeadline(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reads" {
			io.Copy(io.Discard, r.Body)
		}
		for range 8 {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	})
	g := newRig(t, rigOptions{timeouts: timeouts{stall: 300 * time.Millisecond}})
	g.add(o.URL, nil)
	for _, u := range []string{"http://example.com/reads", "http://example.com/ignores", "https://example.com/reads"} {
		r, _ := http.NewRequest("POST", u, strings.NewReader("body"))
		if a := do(t, g.client(""), r); a.body != "xxxxxxxx" {
			t.Errorf("%s: %q", u, a.body)
		}
	}
}

func TestOriginTroubleGivesPagesWithoutDetails(t *testing.T) {
	t.Parallel()
	dead := listen(t)
	dead.Close()
	g := newRig(t, rigOptions{})
	d := g.add("http://"+dead.Addr().String(), nil)
	a := g.get("http://example.com/", "Accept", "text/html")
	wantStatus(t, a.Response, 502)
	if strings.Contains(a.body, "127.0.0.1") || strings.Contains(a.body, "dial") {
		t.Errorf("the page reveals the origin:\n%s", a.body)
	}
	if l := lastLog(t, d, 1); l.Reason != reasonOriginDown || l.Action != "proxy" {
		t.Errorf("log = %+v", l)
	}
}

// ---- cache

func TestCacheHitsAreCountedAndLimitedLikeAnyResponse(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	var hits atomic.Int64
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Alt-Svc", `h3=":443"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(make([]byte, size)))
	})
	g := newRig(t, rigOptions{cache: true})
	d := g.add(o.URL, func(d *model.Domain) { d.Cache.Enabled = true })

	fetch := func(want string, header ...string) answer {
		t.Helper()
		a := g.get("http://example.com/a.css", header...)
		if got := a.Header.Get("X-Cache"); got != want {
			t.Fatalf("X-Cache = %q, want %q", got, want)
		}
		return a
	}
	if a := fetch("MISS"); len(a.body) != size || a.Header.Get("Alt-Svc") != "" {
		t.Errorf("miss: %d bytes, header %v", len(a.body), a.Header)
	}
	before := d.Usage().BytesOut
	if a := fetch("HIT"); len(a.body) != size || a.Header.Get("Age") == "" {
		t.Errorf("hit: %d bytes, header %v", len(a.body), a.Header)
	}
	if l := lastLog(t, d, 2); l.Cache != "HIT" || l.Bytes < size {
		t.Errorf("log = %+v", l)
	}
	near(t, "bytes of a hit", d.Usage().BytesOut-before, size, 500)
	if a := fetch("HIT", "Range", "bytes=10-19"); a.StatusCode != 206 || len(a.body) != 10 {
		t.Errorf("range: %d, %d bytes", a.StatusCode, len(a.body))
	}

	// Over the quota in the middle of a hit, over HTTP/2 too.
	for _, scheme := range []string{"http", "https"} {
		g.Update(d.ID, func(d2 *model.Domain) { d2.Quota.Bytes = 0 })
		if scheme == "https" {
			do(t, g.client(""), req("GET", "https://example.com/a.css")) // another key: warm it
		}
		g.Update(d.ID, func(d2 *model.Domain) {
			d2.Quota = model.QuotaPolicy{Bytes: d.Used() + size/2, Action: model.OverBlock}
		})
		res, err := g.client("").Get(scheme + "://example.com/a.css")
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err == nil || n > size/2+2*maxChunk {
			t.Errorf("%s: hit went on past the quota: %d bytes, %v", scheme, n, err)
		}
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("%d requests reached the origin, want 2", n)
	}
}

func TestCachedObjectsDoNotOutliveTheirDomain(t *testing.T) {
	t.Parallel()
	o := origin(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, "a{}")
	})
	g := newRig(t, rigOptions{cache: true})
	d := g.add(o.URL, func(d *model.Domain) { d.Cache.Enabled = true })
	entries := func() int64 { return g.s.cache.Stats().Entries }

	g.get("http://example.com/a.css")
	g.Update(d.ID, func(d *model.Domain) { d.Cache.Enabled = false })
	if n := entries(); n != 0 {
		t.Errorf("%d objects left after switching the cache off", n)
	}
	if a := g.get("http://example.com/a.css"); a.Header.Get("X-Cache") != "" {
		t.Error("X-Cache without a cache")
	}
	g.Update(d.ID, func(d *model.Domain) { d.Cache.Enabled = true })
	g.get("http://example.com/a.css")
	if n := entries(); n != 1 {
		t.Fatalf("%d objects, want 1", n)
	}
	if err := g.Store.DeleteDomain(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	if err := g.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := entries(); n != 0 {
		t.Errorf("%d objects left after deleting the domain", n)
	}
}

// ---- lifecycle

func TestNothingIsLeftRunningAfterTheDrain(t *testing.T) {
	// Not parallel: it counts goroutines.
	upgraded := upgradeOrigin(t)
	slow := make(chan struct{})
	o := origin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-slow
		}
		io.WriteString(w, "done")
	})
	before := runtime.NumGoroutine()
	g := newRig(t, rigOptions{})
	d := g.add(upgraded.URL, nil)
	g.add(o.URL, func(d *model.Domain) { d.Name = "slow.com" })
	g.upgrade("")
	c := g.client("")
	res, err := c.Get("https://slow.com/slow")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { close(slow) })
	stopped := make(chan struct{})
	go func() { g.stop(); close(stopped) }()
	if b, err := io.ReadAll(res.Body); err != nil || string(b) != "done" {
		t.Errorf("a running response was not allowed to finish: %q, %v", b, err)
	}
	res.Body.Close()
	<-stopped
	if len(d.Recent()) != 1 {
		t.Error("the upgraded connection was not logged before Serve returned")
	}
	c.CloseIdleConnections()
	upgraded.CloseClientConnections()
	o.CloseClientConnections()
	eventually(t, "goroutines are gone", func() bool { return runtime.NumGoroutine() <= before+2 })
	if t.Failed() {
		buf := make([]byte, 1<<20)
		t.Logf("%s", buf[:runtime.Stack(buf, true)])
	}
}

func BenchmarkRequest(b *testing.B) {
	body := make([]byte, 1<<10)
	benchmark(b, body)
}

func BenchmarkDownload(b *testing.B) {
	benchmark(b, make([]byte, 32<<20))
}

func benchmark(b *testing.B, body []byte) {
	o := origin(b, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body)
	})
	g := newRig(b, rigOptions{})
	g.add(o.URL, nil)
	for name, target := range map[string]string{"direct": o.URL, "http": "http://example.com/", "https": "https://example.com/"} {
		b.Run(name, func(b *testing.B) {
			c := g.client("")
			if name == "direct" {
				c = o.Client()
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				res, err := c.Get(target)
				if err != nil {
					b.Fatal(err)
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		})
	}
}

func TestVisitorsStayOnHTTPUntilThereIsACertificate(t *testing.T) {
	t.Parallel()
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") }))
	t.Cleanup(o.Close)
	g := newRig(t, rigOptions{})
	var issued atomic.Bool
	g.s.secure = func(host string) bool { return issued.Load() }
	g.add(o.URL, func(d *model.Domain) { d.ForceHTTPS = true })
	if a := do(t, g.client(""), req("GET", "http://example.com/")); a.StatusCode != 200 {
		t.Errorf("without a certificate: %d", a.StatusCode)
	}
	issued.Store(true)
	if a := do(t, g.client(""), req("GET", "http://example.com/")); a.StatusCode != 308 {
		t.Errorf("with a certificate: %d", a.StatusCode)
	}
}

func TestUploadsOfRefusedRequestsAreCounted(t *testing.T) {
	t.Parallel()
	const size = 100_000
	g := newRig(t, rigOptions{})
	blocked := g.add("http://127.0.0.1:1", func(d *model.Domain) { d.Limits.BlockedCIDRs = []string{"127.0.0.0/8"} })
	away := g.add("http://127.0.0.1:1", func(d *model.Domain) {
		d.Name, d.DirectHost = "away.com", "direct.away.com"
		d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"DE"}, EdgeAction: model.EdgeActionRedirect}
	})
	down := g.add("http://127.0.0.1:1", func(d *model.Domain) { d.Name = "down.com" })
	for _, c := range []struct {
		d      *engine.DomainState
		status int
	}{{blocked, 403}, {away, 307}, {down, 502}} {
		for _, scheme := range []string{"http", "https"} {
			for _, length := range []int64{size, -1} {
				before := c.d.Used()
				r, _ := http.NewRequest("POST", scheme+"://"+c.d.Name+"/", struct{ io.Reader }{strings.NewReader(strings.Repeat("x", size))})
				r.ContentLength = length
				if a := do(t, g.client(""), r); a.StatusCode != c.status {
					t.Errorf("%s: %d, want %d", r.URL, a.StatusCode, c.status)
				}
				eventually(t, "the request ends", func() bool { return c.d.Rate().Conns == 0 })
				if n := c.d.Used() - before; n < size || n > size+5000 {
					t.Errorf("%s with length %d: counted %d bytes, want about %d", r.URL, length, n, size)
				}
			}
		}
	}
}

func TestLargeUploadsAreRefusedAtOnce(t *testing.T) {
	t.Parallel()
	g := newRig(t, rigOptions{})
	d := g.add("http://127.0.0.1:1", func(d *model.Domain) { d.Limits.BlockedCIDRs = []string{"127.0.0.0/8"} })
	const head = "POST / HTTP/1.1\r\nHost: example.com\r\n"
	chunk := "4000\r\n" + strings.Repeat("x", 0x4000) + "\r\n"
	for name, c := range map[string]struct {
		send     string
		min, max int64
	}{
		"announced":     {head + "Content-Length: 50000000\r\n\r\n", 0, 5000},
		"not announced": {head + "Transfer-Encoding: chunked\r\n\r\n" + strings.Repeat(chunk, 40), maxDrain, maxDrain + 5000},
		"asked first":   {head + "Expect: 100-continue\r\nContent-Length: 5000\r\n\r\n", 0, 5000},
	} {
		before, start := d.Used(), time.Now()
		conn := g.dial()
		go io.WriteString(conn, c.send)
		br := bufio.NewReader(conn)
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		wantStatus(t, res, 403)
		io.Copy(io.Discard, res.Body)
		if !res.Close {
			t.Errorf("%s: the connection stays open", name)
		}
		if n := d.Used() - before; n < c.min || n > c.max {
			t.Errorf("%s: counted %d bytes, want %d to %d", name, n, c.min, c.max)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%s: answered after %v", name, took)
		}
		conn.Close()
	}
}
