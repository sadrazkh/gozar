package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/model"
	"gozar/internal/store"
)

// TestWholeServer runs the real program: set it up, log in, add a domain, visit
// it, ask its DNS from two countries, use up the quota and watch the traffic
// move.
func TestWholeServer(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s country=%s\n", r.Host, r.Header.Get("X-Visitor-Country"))
		w.Write(bytes.Repeat([]byte("x"), 100_000))
	}))
	defer origin.Close()
	_, port, _ := net.SplitHostPort(origin.Listener.Addr().String())
	originPort, _ := strconv.Atoi(port)

	cfg := config{data: t.TempDir(), http: freeAddr(t), https: freeAddr(t), dns: freeAddr(t), panel: freeAddr(t)}
	t.Setenv("GOZAR_DATA", cfg.data)
	t.Setenv("GOZAR_PANEL", cfg.panel)
	offline(t, cfg)
	stop := startServer(t, cfg)

	// The first run, with the link that install.sh prints.
	p := newPanel(t, cfg.panel)
	var link bytes.Buffer
	if err := setupLink(&link); err != nil {
		t.Fatal(err)
	}
	code, ok := strings.CutPrefix(strings.TrimSpace(link.String()), p.base+"/#/setup/")
	if !ok || code == "" {
		t.Fatalf("link %q", link.String())
	}
	p.call("GET", "/api/domains", "", 401)
	p.call("POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "correct horse battery",
		"default_lang": "fa", "edge_ipv4": "198.51.100.1", "panel_host": "", "edge_zone": "cdn.test.net"}, 200)
	if err := setupLink(io.Discard); err == nil {
		t.Error("a server that is set up still gives out links")
	}
	p.call("POST", "/api/logout", "", 204)
	p.call("GET", "/api/domains", "", 401)

	// The command line can replace the password while the server runs.
	if err := admin([]string{"-stdin"}, strings.NewReader("another horse battery\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	p.call("POST", "/api/login", `{"username":"admin","password":"correct horse battery"}`, 401)
	p.call("POST", "/api/login", `{"username":"admin","password":"another horse battery"}`, 200)

	// Settings: one network is pinned to Iran so that no GeoIP database is needed.
	s := p.call("GET", "/api/settings", "", 200)
	s["allow_private_origins"] = true
	s["geo_auto_update"] = false
	s["geo_overrides"] = []any{map[string]any{"cidr": "5.160.0.0/16", "country": "IR"}, map[string]any{"cidr": "88.198.0.0/16", "country": "DE"}}
	p.call("PUT", "/api/settings", s, 200)

	d := p.call("POST", "/api/domains", map[string]any{
		"name": "shop.test", "mode": "ns", "enabled": true, "tls_mode": "off",
		"origins": []any{map[string]any{"addr": "127.0.0.1", "port": originPort}},
		"geo":     map[string]any{"mode": "only", "countries": []any{"IR"}, "unknown": "direct"},
		"quota":   map[string]any{"bytes": 250_000, "period": "total", "action": "direct"},
	}, 201)
	id := int64(d["domain"].(map[string]any)["id"].(float64))
	path := fmt.Sprintf("/api/domains/%d", id)

	// DNS splits visitors by country.
	const edge, direct = "198.51.100.1", "127.0.0.1"
	if got := lookup(t, cfg.dns, "shop.test.", "5.160.1.0"); got != edge {
		t.Errorf("Iran got %s", got)
	}
	if got := lookup(t, cfg.dns, "shop.test.", "88.198.1.0"); got != direct {
		t.Errorf("Germany got %s", got)
	}

	// The edge serves the domain, and nothing it was not told to.
	if code, body := visit(t, cfg.http, "shop.test"); code != 200 || !strings.HasPrefix(body, "host=shop.test ") {
		t.Errorf("visit: %d %.60q", code, body)
	}
	if code, _ := visit(t, cfg.http, "example.org"); code != 421 {
		t.Errorf("an unknown host got %d", code)
	}
	used := p.used(path)
	if used < 100_000 || used > 102_000 {
		t.Errorf("counted %v bytes for a 100 kB response", used)
	}

	// Two more visits use up the quota: DNS sends everybody to the origin.
	visit(t, cfg.http, "shop.test")
	visit(t, cfg.http, "shop.test")
	if v := p.call("GET", path, "", 200); v["state"] != "over_quota" {
		t.Errorf("state = %v", v["state"])
	}
	if got := lookup(t, cfg.dns, "shop.test.", "5.160.1.0"); got != direct {
		t.Errorf("over quota, Iran got %s", got)
	}
	p.call("POST", path+"/reset-usage", "", 200)
	if got := lookup(t, cfg.dns, "shop.test.", "5.160.1.0"); got != edge {
		t.Errorf("after a renewal, Iran got %s", got)
	}

	// Counters and logins survive a restart.
	visit(t, cfg.http, "shop.test")
	before := p.used(path)
	stop()
	startServer(t, cfg)
	p.wait()
	if after := p.used(path); after != before || after == 0 {
		t.Errorf("used %v before the restart, %v after", before, after)
	}
}

// offline keeps the program from downloading the country database, which would
// go on after the test.
func offline(t *testing.T, cfg config) {
	t.Helper()
	st, err := store.Open(cfg.db())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := model.DefaultSettings()
	s.GeoAutoUpdate = false
	if err := st.SaveSettings(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

// startServer runs the program until the returned function or the test ends.
func startServer(t *testing.T, cfg config) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.NewTextHandler(t.Output(), nil))) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error("serve:", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

type panel struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newPanel(t *testing.T, addr string) *panel {
	jar, _ := cookiejar.New(nil)
	p := &panel{t: t, base: "https://" + addr, c: &http.Client{Jar: jar, Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}}
	p.wait()
	return p
}

func (p *panel) wait() {
	p.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if res, err := p.c.Get(p.base + "/healthz"); err == nil {
			res.Body.Close()
			return
		}
	}
	p.t.Fatal("the panel did not come up")
}

func (p *panel) call(method, path string, body any, want int) map[string]any {
	p.t.Helper()
	raw, isText := body.(string)
	if !isText {
		b, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		raw = string(b)
	}
	req, err := http.NewRequest(method, p.base+path, strings.NewReader(raw))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("X-Gozar", "1")
	res, err := p.c.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		p.t.Fatalf("%s %s = %d, want %d: %s", method, path, res.StatusCode, want, b)
	}
	var out map[string]any
	json.Unmarshal(b, &out)
	return out
}

func (p *panel) used(path string) float64 {
	p.t.Helper()
	return p.call("GET", path, "", 200)["usage"].(map[string]any)["used"].(float64)
}

func visit(t *testing.T, addr, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", "http://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(b)
}

// lookup asks for an A record on behalf of a visitor in subnet/24.
func lookup(t *testing.T, server, name, subnet string) string {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	m.SetEdns0(1232, false)
	m.IsEdns0().Option = append(m.IsEdns0().Option, &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET,
		Family: 1, SourceNetmask: 24, Address: net.ParseIP(subnet).To4()})
	res, err := dns.Exchange(m, server)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answer) != 1 {
		t.Fatalf("%s for %s: %v", name, subnet, res)
	}
	a, ok := res.Answer[0].(*dns.A)
	if !ok {
		t.Fatalf("%s for %s: %v", name, subnet, res)
	}
	return a.A.String()
}
