package api

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gozar/internal/engine"
	"gozar/internal/model"
)

func domain(name string, edit ...func(*model.Domain)) model.Domain {
	d := model.Domain{Name: name, Mode: model.ModeProxy, Enabled: true, Origins: []model.Origin{{Addr: "9.9.9.9"}}}
	for _, fn := range edit {
		fn(&d)
	}
	return d
}

func ns(d *model.Domain) { d.Mode = model.ModeNS }

func (r *reply) view() (v domainView) {
	r.t.Helper()
	r.into(&v)
	return v
}

func TestDomainLifecycle(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	in := domain("Example.com", func(d *model.Domain) {
		d.ID, d.Slug, d.ShareToken, d.CreatedAt = 77, "chosen", "chosen", 5
		d.Aliases = []string{"www.example.com"}
	})
	d := f.do("POST", "/api/domains", in).want(201).view().Domain
	if d.ID != 1 || d.Name != "example.com" || d.ShareToken != "" || d.CreatedAt == 5 || !regexp.MustCompile(`^[a-z][a-z0-9]{9}$`).MatchString(d.Slug) {
		t.Errorf("created %+v", d)
	}
	if f.Snapshot().Route("www.example.com") == nil {
		t.Error("not served yet")
	}
	if e := f.lastAudit(); e.Action != "domain.create" || e.Target != "example.com" || e.Actor != "root" || e.IP != "192.0.2.10" {
		t.Errorf("audit %+v", e)
	}
	f.do("POST", "/api/domains", domain("www.example.com")).fails(409, "conflict")
	f.do("POST", "/api/domains", domain("bad host")).fails(422, "name: invalid_host")
	f.do("POST", "/api/domains", domain("a.cdn.test.net")).fails(422, "name: reserved_host")

	up := *d
	up.ID, up.Slug, up.ShareToken = 5, "other", "other"
	up.Quota.Bytes, up.Geo = 1000, model.GeoPolicy{Mode: "only", Countries: []string{"ir"}}
	got := f.do("PUT", "/api/domains/1", up).want(200).view().Domain
	if got.ID != 1 || got.Slug != d.Slug || got.ShareToken != "" || got.CreatedAt != d.CreatedAt || got.Quota.Bytes != 1000 || got.Geo.Countries[0] != "IR" {
		t.Errorf("updated %+v", got)
	}
	if e := f.lastAudit(); e.Action != "domain.update" || e.Detail != "geo.countries,geo.mode,quota.bytes" {
		t.Errorf("audit %+v", e)
	}
	f.do("PUT", "/api/domains/1", domain("example.com", func(d *model.Domain) { d.Origins = nil })).fails(422, "origins: required")
	f.do("POST", "/api/domains", domain("another.com")).want(201)
	f.do("PUT", "/api/domains/1", domain("another.com")).fails(409, "conflict")

	var list struct{ Domains []domainView }
	f.do("GET", "/api/domains", nil).want(200).into(&list)
	if len(list.Domains) != 2 || list.Domains[0].Domain.Name != "another.com" {
		t.Errorf("list %+v", list.Domains)
	}
	f.do("DELETE", "/api/domains/1", nil).want(204)
	f.do("GET", "/api/domains/1", nil).fails(404, "not_found")
	if f.Snapshot().Route("example.com") != nil || !slices.Equal(f.cache.purged, []string{""}) {
		t.Error("something of the domain is left")
	}
}

func TestSwitchingADomainOffAlwaysWorks(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	// Today's rules would refuse this one: its origin is private.
	f.Add(func(d *model.Domain) { d.Origins[0].Addr = "10.0.0.1" })
	set := f.Snapshot().Settings
	set.AllowPrivateOrigins = false
	f.do("PUT", "/api/settings", set).want(200)

	if v := f.do("POST", "/api/domains/1/enabled", `{"enabled":false}`).want(200).view(); v.State != "disabled" {
		t.Errorf("state %s", v.State)
	}
	if e := f.lastAudit(); e.Action != "domain.disable" {
		t.Errorf("audit %+v", e)
	}
	f.do("POST", "/api/domains/1/enabled", `{"enabled":true}`).want(200)
	f.do("POST", "/api/domains/1/enabled", `{}`).fails(400, "bad_json")
	if !f.Snapshot().Domain(1).Enabled {
		t.Error("an incomplete request switched it off")
	}
}

func TestUsageAndReset(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	ds := f.Add(func(d *model.Domain) { d.Quota.Bytes = 200 })
	ds.Count("IR", 100, 150)
	v := f.do("GET", "/api/domains/1", nil).want(200).view()
	if v.State != "over_quota" || v.Usage.Used != 250 || v.Usage.Percent != 125 || v.Usage.PeriodEnd <= v.Usage.PeriodStart {
		t.Errorf("before %+v", v)
	}
	v = f.do("POST", "/api/domains/1/reset-usage", nil).want(200).view()
	if v.State != "active" || v.Usage.Used != 0 {
		t.Errorf("after %+v", v)
	}
	if u, err := f.Store.Usages(t.Context()); err != nil || u[1].BytesIn != 0 || u[1].Anchor == 0 {
		t.Errorf("stored %+v, %v", u[1], err)
	}
}

func TestInstructionsPerMode(t *testing.T) {
	t.Parallel()
	d := model.Domain{Name: "example.com", Aliases: []string{"www.example.com"}, Slug: "abc"}
	full := model.Settings{EdgeIPv4: "198.51.100.1", EdgeIPv6: "2001:db8::1", EdgeZone: "cdn.test.net"}
	for _, c := range []struct {
		name    string
		mode    model.Mode
		set     model.Settings
		kind    string
		missing string
		want    string
	}{
		{"proxy", model.ModeProxy, full, "a", "", "A example.com 198.51.100.1, AAAA example.com 2001:db8::1, A www.example.com 198.51.100.1, AAAA www.example.com 2001:db8::1"},
		{"proxy without an address", model.ModeProxy, model.Settings{EdgeIPv6: "2001:db8::1"}, "a", "edge_ipv4", ""},
		{"cname", model.ModeCNAME, full, "cname", "", "CNAME example.com abc.cdn.test.net, CNAME www.example.com abc.cdn.test.net"},
		{"cname without a zone", model.ModeCNAME, model.Settings{EdgeIPv4: "198.51.100.1"}, "cname", "edge_zone", ""},
		{"ns", model.ModeNS, full, "ns", "", "NS example.com ns1.cdn.test.net, NS example.com ns2.cdn.test.net"},
		{"ns with own names", model.ModeNS, model.Settings{EdgeIPv4: "198.51.100.1", NS1: "a.host.ir", NS2: "b.host.ir"}, "ns", "", "NS example.com a.host.ir, NS example.com b.host.ir"},
		{"ns with nothing set up", model.ModeNS, model.Settings{}, "ns", "edge_ipv4", ""},
	} {
		d.Mode = c.mode
		in := instruct(&c.set, &d)
		var got []string
		for _, r := range in.Records {
			got = append(got, r.Type+" "+r.Name+" "+r.Value)
		}
		if in.Kind != c.kind || in.Missing != c.missing || strings.Join(got, ", ") != c.want {
			t.Errorf("%s: %+v", c.name, in)
		}
	}
}

func TestSimulateExplainsBothDecisions(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(func(d *model.Domain) {
		d.Mode, d.Geo = model.ModeCNAME, model.GeoPolicy{Mode: "only", Countries: []string{"IR"}, EdgeAction: "block"}
	})
	f.Add(func(d *model.Domain) { d.Name = "plain.com" })
	get := func(path string) (v simulation) {
		f.do("GET", path, nil).want(200).into(&v)
		return v
	}
	if v := get("/api/domains/1/simulate?ip=5.160.0.1"); v.Country != "IR" || !v.DNS.Edge ||
		!slices.Equal(v.DNS.Answers, []string{"198.51.100.1", "2001:db8::1"}) || v.HTTP.Action != "proxy" {
		t.Errorf("Iran: %+v %+v", v, v.DNS)
	}
	if v := get("/api/domains/1/simulate?ip=88.198.0.1"); v.Country != "DE" || v.DNS.Edge ||
		!slices.Equal(v.DNS.Answers, []string{"9.9.9.9"}) || v.HTTP.Action != "block" || v.HTTP.Status != 403 {
		t.Errorf("Germany: %+v %+v", v, v.DNS)
	}
	if v := get("/api/domains/2/simulate?ip=5.160.0.1"); v.DNS != nil {
		t.Errorf("proxy mode has a DNS decision: %+v", v.DNS)
	}
	f.do("GET", "/api/domains/1/simulate?ip=nonsense", nil).fails(400, "bad_json")
	if n := len(f.Snapshot().Domain(1).Recent()); n != 0 {
		t.Error("simulating was counted")
	}
}

func TestCheckPurgeAndRequests(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	ds := f.Add(nil)
	f.checker.status = model.DNSStatus{State: "wrong", Hosts: []model.DNSHost{{Host: "example.com"}}}
	v := f.do("POST", "/api/domains/1/check", nil).want(200).view()
	if v.DNS.State != "wrong" || len(f.checker.checked) != 1 || len(f.certs.retried) != 1 {
		t.Errorf("check: %+v, %v, %v", v.DNS, f.checker.checked, f.certs.retried)
	}
	if v.Origins[0].Port != 80 || v.Origins[0].CheckedAt != 0 || v.Origins[0].IPs == nil {
		t.Errorf("unchecked origin %+v", v.Origins[0])
	}
	if body := f.do("POST", "/api/domains/1/purge", `{"path":"/img/"}`).want(200).Body.String(); body != `{"purged":3}` {
		t.Errorf("purge: %s", body)
	}
	f.do("POST", "/api/domains/1/purge", `{"path":"img/"}`).fails(422, "path: invalid")
	for i := range 3 {
		ds.Done(model.RequestLog{At: int64(i), Path: "/"})
	}
	var r struct{ Requests []model.RequestLog }
	f.do("GET", "/api/domains/1/requests", nil).want(200).into(&r)
	if len(r.Requests) != 3 || r.Requests[0].At != 2 {
		t.Errorf("requests %+v", r.Requests)
	}
}

func TestCustomCertificates(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	put := func(cert string) *reply {
		return f.do("PUT", "/api/domains/1/cert", map[string]string{"cert_pem": cert, "key_pem": "key"})
	}
	for _, reason := range []string{"invalid", "key_mismatch", "expired", "wrong_host"} {
		put(reason).fails(422, "cert_pem: "+reason)
	}
	r := put("good").want(200)
	if v := r.view(); v.Domain.TLSMode != "custom" || v.CertNotAfter != 2_000_000_000 {
		t.Errorf("uploaded %+v", v)
	}
	if strings.Contains(r.Body.String(), "key_pem") {
		t.Error("the key came back")
	}
	if v := f.do("DELETE", "/api/domains/1/cert", nil).want(200).view(); v.Domain.TLSMode != "auto" || v.CertNotAfter != 0 {
		t.Errorf("deleted %+v", v)
	}
	if certs, _ := f.Store.CustomCerts(t.Context()); len(certs) != 0 {
		t.Error("the key is still stored")
	}
}

func TestRecords(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.example.com" })
	f.Add(func(d *model.Domain) {
		d.Mode, d.Aliases = model.ModeNS, []string{"www.example.com"}
		d.Origins = []model.Origin{{Addr: "9.9.9.9"}, {Addr: "2620:fe::9"}}
	})
	const path = "/api/domains/1/records"
	var a model.Record
	f.do("POST", path, model.Record{ID: 9, DomainID: 9, Name: "api", Type: "a", Content: "8.8.8.8", Proxied: true}).want(201).into(&a)
	if a.ID != 1 || a.DomainID != 1 || a.Type != "A" || a.TTL != 300 {
		t.Errorf("created %+v", a)
	}
	if f.Snapshot().Route("api.example.com") == nil {
		t.Error("a proxied record is not served")
	}
	if e := f.lastAudit(); e.Action != "record.create" || e.Target != "example.com" || e.Detail != "api A" {
		t.Errorf("audit %+v", e)
	}
	f.do("POST", path, a).fails(409, "conflict")
	f.do("POST", path, model.Record{Name: "@", Type: "A", Content: "8.8.8.8"}).fails(422, "name: managed_by_origins")
	f.do("POST", path, model.Record{Name: "panel", Type: "A", Content: "8.8.8.8", Proxied: true}).fails(422, "name: reserved_host")
	f.do("POST", path, model.Record{Name: "panel", Type: "A", Content: "8.8.8.8"}).want(201)

	a.Content = "8.8.4.4"
	f.do("PUT", path+"/1", a).want(200)
	f.do("PUT", path+"/0", a).fails(404, "not_found") // 0 would mean a new record to the store
	f.do("PUT", path+"/99", model.Record{Name: "new", Type: "TXT", Content: "x"}).fails(404, "not_found")

	var v struct{ Records, Managed []model.Record }
	f.do("GET", path, nil).want(200).into(&v)
	if len(v.Records) != 2 || v.Records[0].Content != "8.8.4.4" {
		t.Errorf("records %+v", v.Records)
	}
	var managed []string
	for _, r := range v.Managed {
		managed = append(managed, r.Name+" "+r.Type+" "+r.Content)
	}
	if want := []string{"@ A 9.9.9.9", "@ AAAA 2620:fe::9", "www A 9.9.9.9", "www AAAA 2620:fe::9"}; !slices.Equal(managed, want) {
		t.Errorf("managed %q", managed)
	}

	f.do("DELETE", path+"/1", nil).want(204)
	f.do("DELETE", path+"/1", nil).fails(404, "not_found")
	if f.Snapshot().Route("api.example.com") != nil {
		t.Error("a deleted record is still served")
	}
}

func TestStoredRecordsMustFitTheNewHostnames(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.example.com" })
	ds := f.Add(ns)
	f.Record(ds, model.Record{Name: "shop", Type: "CNAME", Content: "shop.host.com"})
	f.Record(ds, model.Record{Name: "mail", Type: "MX", Content: "mx.host.com"})
	withAlias := func(alias string, mode model.Mode) model.Domain {
		return domain("example.com", func(d *model.Domain) { d.Mode, d.Aliases = mode, []string{alias} })
	}
	f.do("PUT", "/api/domains/1", withAlias("shop.example.com", model.ModeNS)).fails(422, "aliases: record_conflict")
	f.do("PUT", "/api/domains/1", withAlias("mail.example.com", model.ModeNS)).want(200)

	// Outside ns mode the records are kept but do not matter, until the way back.
	f.do("PUT", "/api/domains/1", withAlias("shop.example.com", model.ModeProxy)).want(200)
	var v struct{ Records, Managed []model.Record }
	f.do("GET", "/api/domains/1/records", nil).want(200).into(&v)
	if len(v.Records) != 2 || len(v.Managed) != 0 {
		t.Errorf("records in proxy mode: %+v", v)
	}
	f.do("PUT", "/api/domains/1", withAlias("shop.example.com", model.ModeNS)).fails(422, "aliases: record_conflict")

	// Renaming the zone moves its proxied records along.
	f.do("PUT", "/api/domains/1", domain("example.org", ns)).want(200)
	f.do("POST", "/api/domains/1/records", model.Record{Name: "panel", Type: "A", Content: "8.8.8.8", Proxied: true}).want(201)
	f.do("PUT", "/api/domains/1", domain("example.com", ns)).fails(422, "name: reserved_host")
}

func TestSharePageShowsUsageAndNothingElse(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.BrandName, s.SupportText = "My CDN", "call me" })
	f.Add(func(d *model.Domain) {
		d.Note, d.DirectHost, d.OriginHost = "owes me money", "direct.example.com", "backend.internal.net"
		d.Quota.Bytes = 1000
	})
	token := f.do("POST", "/api/domains/1/share", `{"enabled":true}`).want(200).view().Domain.ShareToken
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`).MatchString(token) {
		t.Fatalf("token %q", token)
	}
	if e := f.lastAudit(); strings.Contains(e.Detail+e.Target, token) {
		t.Error("the token is in the audit log")
	}
	cookie := f.cookie
	f.cookie = ""
	r := f.do("GET", "/api/public/share/"+token, nil).want(200)
	for _, secret := range []string{"9.9.9.9", "owes", "direct.", "backend", "198.51.100", token, "slug", "origin"} {
		if strings.Contains(r.Body.String(), secret) {
			t.Errorf("%q is on the public page: %s", secret, r.Body)
		}
	}
	var v shareView
	r.into(&v)
	if v.BrandName != "My CDN" || v.SupportText != "call me" || v.Domain != "example.com" || v.State != "active" || v.Quota.Bytes != 1000 || len(v.Series) != 30 {
		t.Errorf("share %+v", v)
	}
	f.do("GET", "/api/public/share/guess", nil).fails(404, "not_found")

	f.cookie = cookie
	again := f.do("POST", "/api/domains/1/share", `{"enabled":true}`).want(200).view().Domain.ShareToken
	if again == token {
		t.Error("enabling again kept the old link")
	}
	f.do("POST", "/api/domains/1/share", `{"enabled":false}`).want(200)
	for _, old := range []string{token, again} {
		f.do("GET", "/api/public/share/"+old, nil).fails(404, "not_found")
	}
}

func TestSharePageIsRateLimitedPerClient(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.cookie = ""
	for range sharePerMinute {
		f.do("GET", "/api/public/share/x", nil).fails(404, "not_found")
	}
	r := f.do("GET", "/api/public/share/x", nil)
	r.fails(429, "too_many_attempts")
	if r.Header().Get("Retry-After") != "60" {
		t.Errorf("Retry-After %q", r.Header().Get("Retry-After"))
	}
	f.remote = "192.0.2.99:1"
	f.do("GET", "/api/public/share/x", nil).fails(404, "not_found")
	f.remote = "192.0.2.10:1"
	f.clock = f.clock.Add(61 * 1e9)
	f.do("GET", "/api/public/share/x", nil).fails(404, "not_found")
}

func TestOverviewCountsEveryDomainOnce(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.checker.status.State, f.certs.state = "wrong", "failed"
	f.Add(func(d *model.Domain) { d.Name = "ok.com" })
	f.Add(func(d *model.Domain) { d.Name, d.Enabled = "off.com", false })
	f.Add(func(d *model.Domain) { d.Name, d.ExpiresAt = "old.com", 1 })
	f.Add(func(d *model.Domain) {
		d.Name, d.ExpiresAt, d.Quota.Action, d.Quota.ThrottleKbps = "slow.com", 1, "throttle", 64
	})
	f.Add(func(d *model.Domain) { d.Name, d.Quota.Bytes, d.Origins[0].Addr = "full.com", 10, "8.8.8.8" }).Count("IR", 0, 11)
	f.Health.Set(model.OriginHealth{Addr: "8.8.8.8", Port: 80})
	var v struct{ Counts countsView }
	f.do("GET", "/api/overview", nil).want(200).into(&v)
	if want := (countsView{Domains: 5, Active: 1, OverQuota: 1, Expired: 2, Disabled: 1, DNSWrong: 5, CertsFailed: 5, OriginsDown: 1}); v.Counts != want {
		t.Errorf("counts %+v", v.Counts)
	}
}

func TestLiveKeysDomainsByID(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil).Open()
	var v struct {
		Samples []engine.Sample
		Domains map[string]engine.Rate
	}
	r := f.do("GET", "/api/live", nil).want(200)
	r.into(&v)
	if v.Samples == nil || v.Domains["1"].Conns != 1 || !json.Valid(r.Body.Bytes()) {
		t.Errorf("live %s", r.Body)
	}
}
