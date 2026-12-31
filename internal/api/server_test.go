package api

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gozar/internal/model"
	"gozar/internal/store"
)

// ---- statistics

// hour stores one request of size bytes in the hour that contains at.
func (f *fixture) hour(id int64, at string, bytes int64) {
	f.T.Helper()
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		f.T.Fatal(err)
	}
	day := t.Unix() / 86400 * 86400
	err = f.Store.Flush(f.T.Context(), []model.TrafficDelta{{DomainID: id, Day: day,
		Hour:      model.HourPoint{At: t.Unix() / 3600 * 3600, BytesOut: bytes, Requests: 1},
		Countries: []model.CountryPoint{{Country: "IR", Requests: 1, Bytes: bytes}},
		DNS:       []model.DNSPoint{{Country: "IR", Edge: 1}}}})
	if err != nil {
		f.T.Fatal(err)
	}
}

func (f *fixture) at(clock string) {
	f.T.Helper()
	t, err := time.Parse(time.RFC3339, clock)
	if err != nil {
		f.T.Fatal(err)
	}
	f.clock = t
	f.cookie = f.newSession("session at " + clock)
}

func unix(t *testing.T, s string) int64 {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v.Unix()
}

func TestHourlyStatsFillGapsAndCompareWithTheDayBefore(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	f.at("2026-06-10T10:20:00Z")
	f.hour(1, "2026-06-10T10:00:00Z", 1)   // the current hour
	f.hour(1, "2026-06-09T11:00:00Z", 10)  // the first one
	f.hour(1, "2026-06-09T10:00:00Z", 100) // before
	f.hour(1, "2026-06-08T11:00:00Z", 1000)
	f.hour(1, "2026-06-08T10:00:00Z", 10000) // too old even for that

	var v statsView
	f.do("GET", "/api/domains/1/stats?range=24h", nil).want(200).into(&v)
	if len(v.Series) != 24 || v.Step != 3600 || v.From != unix(t, "2026-06-09T11:00:00Z") || v.To != unix(t, "2026-06-10T11:00:00Z") {
		t.Fatalf("%d buckets, %d to %d", len(v.Series), v.From, v.To)
	}
	for i, p := range v.Series {
		if p.At != v.From+int64(i)*3600 {
			t.Fatalf("bucket %d is at %d", i, p.At)
		}
	}
	if v.Series[0].BytesOut != 10 || v.Series[1].Requests != 0 || v.Series[23].BytesOut != 1 {
		t.Errorf("series %+v", v.Series)
	}
	if v.Totals.BytesOut != 11 || v.Totals.Requests != 2 || v.Totals.At != 0 || v.Previous.BytesOut != 1100 || v.Previous.At != 0 {
		t.Errorf("totals %+v, previous %+v", v.Totals, v.Previous)
	}
	if len(v.Countries) != 1 || len(v.DNS) != 1 {
		t.Errorf("countries %+v, dns %+v", v.Countries, v.DNS)
	}
}

func TestDailyStatsFollowTheLocalDay(t *testing.T) {
	t.Parallel()
	f := setup(t, nil) // Tehran, UTC+3:30
	f.Add(nil)
	f.Add(func(d *model.Domain) { d.Name = "other.com" })
	f.at("2026-06-10T21:00:00Z")           // 00:30 on the 11th in Tehran
	f.hour(1, "2026-06-10T21:00:00Z", 1)   // starts at 00:30 on the 11th
	f.hour(1, "2026-06-10T20:00:00Z", 10)  // starts at 23:30 on the 10th
	f.hour(1, "2026-06-04T21:00:00Z", 100) // 5th, the first of seven days
	f.hour(1, "2026-06-04T20:00:00Z", 1000)
	f.hour(2, "2026-06-10T21:00:00Z", 5)

	var v statsView
	f.do("GET", "/api/domains/1/stats?range=7d", nil).want(200).into(&v)
	if len(v.Series) != 7 || v.Step != 86400 || v.From != unix(t, "2026-06-05T00:00:00+03:30") || v.To != unix(t, "2026-06-12T00:00:00+03:30") {
		t.Fatalf("%d buckets, %d to %d", len(v.Series), v.From, v.To)
	}
	if v.Series[6].At != unix(t, "2026-06-11T00:00:00+03:30") || v.Series[6].BytesOut != 1 || v.Series[5].BytesOut != 10 || v.Series[0].BytesOut != 100 {
		t.Errorf("series %+v", v.Series)
	}
	if v.Totals.BytesOut != 111 || v.Previous.BytesOut != 1000 {
		t.Errorf("totals %+v, previous %+v", v.Totals, v.Previous)
	}

	var all overviewView
	f.do("GET", "/api/overview?range=30d", nil).want(200).into(&all)
	if len(all.Series) != 30 || all.Series[29].BytesOut != 6 || len(all.Top) != 2 || all.Top[0].Name != "example.com" {
		t.Errorf("overview %+v", all)
	}
	f.do("GET", "/api/overview?range=1y", nil).fails(400, "bad_json")
	f.do("GET", "/api/overview", nil).want(200).into(&all)
	if all.Range != "24h" {
		t.Errorf("default range %q", all.Range)
	}
}

func TestReportCoversWholeLocalDays(t *testing.T) {
	t.Parallel()
	f := setup(t, nil) // Tehran, UTC+3:30
	f.Add(nil)
	f.Add(func(d *model.Domain) { d.Name = "other.com" })
	f.Add(func(d *model.Domain) { d.Name = "idle.com" })
	f.at("2026-06-20T10:00:00Z")
	f.hour(1, "2026-06-09T20:00:00Z", 1)      // 23:30 on the 9th: the period before
	f.hour(1, "2026-06-09T21:00:00Z", 10)     // 00:30 on the 10th: the first hour
	f.hour(2, "2026-06-11T20:00:00Z", 100)    // 23:30 on the 11th: the last one
	f.hour(2, "2026-06-11T21:00:00Z", 1000)   // the 12th
	f.hour(1, "2026-06-07T21:00:00Z", 10000)  // the first hour of the period before
	f.hour(1, "2026-06-07T20:00:00Z", 100000) // too old even for that

	var v reportView
	f.do("GET", "/api/report?from=2026-06-10&to=2026-06-11", nil).want(200).into(&v)
	if len(v.Series) != 2 || v.Range != "custom" || v.From != unix(t, "2026-06-10T00:00:00+03:30") || v.To != unix(t, "2026-06-12T00:00:00+03:30") {
		t.Fatalf("%s: %d buckets, %d to %d", v.Range, len(v.Series), v.From, v.To)
	}
	if v.Series[0].BytesOut != 10 || v.Series[1].BytesOut != 100 || v.Totals.BytesOut != 110 || v.Previous.BytesOut != 10001 {
		t.Errorf("series %+v, totals %+v, previous %+v", v.Series, v.Totals, v.Previous)
	}
	if len(v.Domains) != 3 || v.Domains[0].Name != "other.com" || v.Domains[0].Totals.BytesOut != 100 || v.Domains[0].Totals.Requests != 1 ||
		v.Domains[1].Name != "example.com" || v.Domains[1].Totals.BytesOut != 10 || v.Domains[2].Name != "idle.com" || v.Domains[2].Totals.Requests != 0 {
		t.Errorf("domains %+v", v.Domains)
	}
	// UTC days: the 10th and the 11th, so the hour on the evening of the 9th is not among them.
	if len(v.Countries) != 1 || v.Countries[0].Bytes != 1100 || v.Domains[0].Edge != 2 || v.Domains[1].Edge != 0 {
		t.Errorf("countries %+v, domains %+v", v.Countries, v.Domains)
	}

	f.do("GET", "/api/report?from=2026-06-10&to=2026-06-11&domain=1", nil).want(200).into(&v)
	if len(v.Domains) != 1 || v.Domains[0].DomainID != 1 || v.Totals.BytesOut != 10 {
		t.Errorf("one domain: %+v, totals %+v", v.Domains, v.Totals)
	}
	f.do("GET", "/api/report?from=2025-06-01&to=2025-06-30", nil).want(200).into(&v)
	if v.Previous != (model.HourPoint{}) {
		t.Errorf("compared with days no longer on record: %+v", v.Previous)
	}

	f.do("GET", "/api/report?from=2026-06-10&to=2026-06-10&domain=9", nil).fails(404, "not_found")
	f.do("GET", "/api/report?from=2026-06-10&to=2026-06-10&domain=x", nil).fails(404, "not_found")
	for _, q := range []string{"", "?from=2026-06-10", "?from=2026-06-11&to=2026-06-10", "?from=2026-02-30&to=2026-03-01", "?from=2025-01-01&to=2026-06-01", "?from=0001-01-01&to=9999-12-31"} {
		f.do("GET", "/api/report"+q, nil).fails(400, "bad_json")
	}
}

func TestDaysWithClockChanges(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ zone, now, starts string }{
		// 25 hours on the 25th.
		{"Europe/Berlin", "2026-10-26T12:00:00Z", "2026-10-25T00:00:00+02:00 2026-10-26T00:00:00+01:00"},
		// Midnight is skipped: the day starts at 01:00.
		{"America/Santiago", "2026-09-06T18:00:00Z", "2026-09-05T00:00:00-04:00 2026-09-06T01:00:00-03:00"},
		{"Africa/Cairo", "2026-04-24T12:00:00Z", "2026-04-23T00:00:00+02:00 2026-04-24T01:00:00+03:00"},
		// 00:00 to 01:00 happens twice on November 1st.
		{"America/Havana", "2026-11-01T18:00:00Z", "2026-10-31T00:00:00-04:00 2026-11-01T00:00:00-04:00"},
	} {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		sp, _ := newSpan("7d", time.Unix(unix(t, c.now), 0), loc)
		for i, want := range strings.Fields(c.starts) {
			if got := time.Unix(sp.starts[5+i], 0).In(loc).Format(time.RFC3339); got != want {
				t.Errorf("%s: day starts at %s, want %s", c.zone, got, want)
			}
		}
	}
}

// ---- settings

const botToken = "123:very-secret"

func TestTheTelegramTokenNeverLeavesTheServer(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	set := f.Snapshot().Settings
	put := func(token string) (v model.Settings) {
		set.Notify.TelegramToken = token
		r := f.do("PUT", "/api/settings", set).want(200)
		r.into(&v)
		return v
	}
	if v := put(botToken); v.Notify.TelegramToken != "" || !v.Notify.TelegramTokenSet {
		t.Errorf("answer %+v", v.Notify)
	}
	if e := f.lastAudit(); e.Action != "settings.update" || !strings.Contains(e.Detail, "notify.telegram_token") || strings.Contains(e.Detail, "secret") {
		t.Errorf("audit %+v", e)
	}
	if v := put(""); !v.Notify.TelegramTokenSet || f.Snapshot().Settings.Notify.TelegramToken != botToken {
		t.Error("saving other settings lost the token")
	}
	for _, p := range f.privateRoutes() {
		if path, ok := strings.CutPrefix(p, "GET "); ok && !strings.Contains(path, "{") && path != "/api/backup" {
			if strings.Contains(f.do("GET", path, nil).Body.String(), "very-secret") {
				t.Errorf("%s returns the token", path)
			}
		}
	}
	set.Notify.TelegramChatID = "42"
	put("")
	f.notifier.err = errors.New("Post https://api.telegram.org/bot" + botToken + "/sendMessage: timeout")
	f.do("POST", "/api/settings/test-notify", nil).fails(422, "notify: delivery_failed")
	if log := f.log.String(); strings.Contains(log, "very-secret") || !strings.Contains(log, "timeout") {
		t.Errorf("log: %s", log)
	}
	if v := put("-"); v.Notify.TelegramTokenSet || f.Snapshot().Settings.Notify.TelegramToken != "" {
		t.Error("the token was not deleted")
	}
	f.do("POST", "/api/settings/test-notify", nil).fails(422, "notify: not_configured")
}

func TestTestNotification(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.Notify.WebhookURL = "https://hooks.example.net/x" })
	f.do("POST", "/api/settings/test-notify", nil).want(204)
	if len(f.notifier.sent) != 1 || f.notifier.sent[0].Kind != "test" {
		t.Errorf("sent %+v", f.notifier.sent)
	}
}

func TestSavingWithoutAChangeIsNotRecorded(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	v := f.Snapshot().Settings
	v.BrandName = "Another name"
	f.do("PUT", "/api/settings", v).want(200)
	first := f.lastAudit()
	f.do("PUT", "/api/settings", v).want(200)
	if again := f.lastAudit(); again.ID != first.ID || first.Action != "settings.update" {
		t.Errorf("audit %+v after %+v", again, first)
	}
}

func TestSettingsMustNotBreakDomains(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	save := func(edit func(*model.Settings)) *reply {
		set := f.Snapshot().Settings
		edit(&set)
		return f.do("PUT", "/api/settings", set)
	}
	noZone := func(s *model.Settings) { s.EdgeZone = "" }
	f.Add(nil)
	save(noZone).want(200) // proxy mode does not need it
	save(func(s *model.Settings) { s.EdgeZone, s.NS1 = "cdn.test.net", "ns1.host.ir" }).want(200)
	d := f.Add(func(d *model.Domain) {
		d.Name, d.Mode, d.Origins = "zone.com", model.ModeNS, []model.Origin{{Addr: "8.8.8.8"}, {Addr: "2620:fe::9"}}
	})
	f.Record(d, model.Record{Name: "app", Type: "A", Content: "1.1.1.1", Proxied: true})

	save(noZone).fails(422, "edge_zone: in_use")
	save(func(s *model.Settings) { s.EdgeZone, s.EdgeIPv4 = "", "" }).fails(422, "edge_zone: in_use")
	save(func(s *model.Settings) { s.EdgeIPv4 = "" }).fails(422, "edge_ipv4: required")
	save(func(s *model.Settings) { s.EdgeZone = "zone.com" }).fails(422, "edge_zone: in_use")
	save(func(s *model.Settings) { s.PanelHost = "Example.com" }).fails(422, "panel_host: in_use")
	save(func(s *model.Settings) { s.PanelHost = "app.zone.com" }).fails(422, "panel_host: in_use")
	save(func(s *model.Settings) { s.EdgeIPv4 = "8.8.8.8" }).fails(422, "edge_ipv4: in_use")
	save(func(s *model.Settings) { s.EdgeIPv4 = "1.1.1.1" }).fails(422, "edge_ipv4: in_use")
	save(func(s *model.Settings) { s.EdgeIPv6 = "2620:fe::9" }).fails(422, "edge_ipv6: in_use")
	save(func(s *model.Settings) { s.Timezone = "Mars/Base" }).fails(422, "timezone: invalid")
	save(func(s *model.Settings) { s.EdgeZone, s.PanelHost = "other.net", "panel.zone.com" }).want(200)
	if s := f.Snapshot().Settings; s.EdgeZone != "other.net" || s.EdgeIPv4 != "198.51.100.1" {
		t.Errorf("settings %+v", s)
	}
}

func TestGeoUpdate(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	var info model.GeoInfo
	f.do("POST", "/api/geo/update", nil).want(200).into(&info)
	if !info.Loaded || f.lastAudit().Action != "geo.update" {
		t.Errorf("info %+v", info)
	}
	f.geo.err = errors.New("404")
	f.do("POST", "/api/geo/update", nil).fails(422, "geo_url: download_failed")
}

// ---- system

func TestAuditLogPages(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	for range 210 {
		if err := f.Store.Audit(t.Context(), model.AuditEntry{Action: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(query string) (first int64, n int) {
		var v struct{ Entries []model.AuditEntry }
		f.do("GET", "/api/audit"+query, nil).want(200).into(&v)
		if len(v.Entries) == 0 {
			return 0, 0
		}
		return v.Entries[0].ID, len(v.Entries)
	}
	for query, want := range map[string][2]int64{"": {210, 50}, "?before=0&limit=5": {210, 5}, "?before=10&limit=1000": {9, 9}, "?limit=1000": {210, 200}, "?before=1": {0, 0}} {
		if first, n := page(query); first != want[0] || int64(n) != want[1] {
			t.Errorf("%q: %d entries from %d", query, n, first)
		}
	}
	f.do("GET", "/api/audit?limit=x", nil).fails(400, "bad_json")
	f.do("GET", "/api/audit?before=-1", nil).fails(400, "bad_json")
}

func TestSystem(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	if err := os.WriteFile(f.s.DBPath, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	var v systemView
	f.do("GET", "/api/system", nil).want(200).into(&v)
	if v.Version != "1.2.3" || v.DBBytes != 100 || v.MemBytes == 0 || len(v.Listeners) != 1 || v.DetectedIPs == nil {
		t.Errorf("system %+v", v)
	}
}

func TestBackupIsAWorkingDatabase(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	f.at("2026-06-10T21:00:00Z")
	srv := httptest.NewServer(f.h) // over a real connection, with its deadlines
	defer srv.Close()
	req, _ := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/api/backup", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: f.cookie})
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || int64(len(data)) != res.ContentLength {
		t.Fatalf("status %d, %d of %d bytes, %v", res.StatusCode, len(data), res.ContentLength, err)
	}
	if got := res.Header.Get("Content-Disposition"); got != `attachment; filename="gozar-backup-20260611-0030.db"` {
		t.Errorf("Content-Disposition %q", got)
	}
	path := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if list, err := st.Domains(t.Context()); err != nil || len(list) != 1 || list[0].Name != "example.com" {
		t.Errorf("domains %+v, %v", list, err)
	}
	if left, _ := os.ReadDir(filepath.Dir(f.s.DBPath)); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	f.s.backingUp.Lock()
	defer f.s.backingUp.Unlock()
	f.do("GET", "/api/backup", nil).fails(429, "too_many_attempts")
}

// ---- static files

func TestStaticFiles(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.cookie = ""
	gz := func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip, br") }

	for path, want := range map[string]string{"/": "panel", "/s/some-token": "share", "/share.html": "share"} {
		r := f.do("GET", path, nil).want(200)
		if !strings.Contains(r.Body.String(), want) || r.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("%s: %s %v", path, r.Body, r.Header())
		}
	}
	for _, path := range []string{"/js", "/js/", "/nothing", "/s/", "/s/a/b", "/js/app.js/", "/%2e%2e/go.mod", "/panel/domains"} {
		if r := f.do("GET", path, nil); r.Code != 404 && r.Code/100 != 3 {
			t.Errorf("%s: status %d", path, r.Code)
		}
	}
	f.do("POST", "/", nil).want(404)

	plain, packed := f.do("GET", "/js/app.js", nil).want(200), f.do("GET", "/js/app.js", nil, gz).want(200)
	if packed.Header().Get("Content-Encoding") != "gzip" || packed.Body.Len() >= plain.Body.Len() || packed.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("not compressed: %v", packed.Header())
	}
	zr, err := gzip.NewReader(packed.Body)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(zr); !bytes.Equal(data, plain.Body.Bytes()) {
		t.Error("compressed content differs")
	}
	if ct := packed.Header().Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	if f.do("GET", "/img/dot.png", nil, gz).Header().Get("Content-Encoding") != "" {
		t.Error("an image was compressed again")
	}
	tags := map[string]bool{}
	for _, r := range []*reply{plain, packed} {
		tag := r.Header().Get("ETag")
		if !regexp.MustCompile(`^"[0-9a-f]{32}(-gz)?"$`).MatchString(tag) || r.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("caching headers %v", r.Header())
		}
		tags[tag] = true
	}
	if len(tags) != 2 {
		t.Error("both encodings have the same ETag")
	}
	again := f.do("GET", "/js/app.js", nil, gz, func(r *http.Request) { r.Header.Set("If-None-Match", packed.Header().Get("ETag")) })
	if again.want(304).Body.Len() != 0 {
		t.Error("304 with a body")
	}
}

func TestHealthz(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.cookie = ""
	if body := f.do("GET", "/healthz", nil).want(200).Body.String(); body != "ok" {
		t.Errorf("body %q", body)
	}
}

// ---- over a real connection

func TestSlowRoutesOutliveTheServersTimeouts(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	f.checker.hook = func() { time.Sleep(300 * time.Millisecond) }
	for _, http2 := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(f.h)
		srv.EnableHTTP2 = http2
		srv.Config.ReadTimeout, srv.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
		srv.StartTLS()
		defer srv.Close()
		req, _ := http.NewRequestWithContext(t.Context(), "POST", srv.URL+"/api/domains/1/check", strings.NewReader("{}"))
		req.Header.Set("X-Gozar", "1")
		req.AddCookie(&http.Cookie{Name: cookieName, Value: f.cookie})
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("http2 %v: %v", http2, err)
		}
		res.Body.Close()
		if res.StatusCode != 200 || (res.ProtoMajor == 2) != http2 {
			t.Errorf("%s: status %d: %s", res.Proto, res.StatusCode, f.log)
		}
	}
}
