package engine

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"gozar/internal/model"
	"gozar/internal/store"
)

type fakeGeo map[string]string

func (g fakeGeo) Country(a netip.Addr) string      { return g[a.String()] }
func (g fakeGeo) SetOverrides([]model.GeoOverride) {}

var (
	iran    = netip.MustParseAddr("5.160.0.1")
	germany = netip.MustParseAddr("88.198.0.1")
	nowhere = netip.MustParseAddr("203.0.113.9")
)

type fixture struct {
	*Engine
	t     *testing.T
	clock time.Time
	path  string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "g.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := model.DefaultSettings()
	s.EdgeIPv4, s.EdgeZone = "198.51.100.1", "cdn.test.net"
	if err := st.SaveSettings(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	geo := fakeGeo{iran.String(): "IR", germany.String(): "DE"}
	e, err := New(context.Background(), st, geo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{Engine: e, t: t, clock: time.Now(), path: path}
	e.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) add(edit func(*model.Domain)) *DomainState {
	f.t.Helper()
	d := model.Domain{Name: "example.com", Mode: model.ModeNS, Slug: "abc123", Enabled: true,
		Origins: []model.Origin{{Addr: "9.9.9.9"}}}
	edit(&d)
	s := f.Snapshot().Settings
	if err := d.Normalize(&s); err != nil {
		f.t.Fatal(err)
	}
	if err := f.Store.CreateDomain(context.Background(), &d); err != nil {
		f.t.Fatal(err)
	}
	f.reload()
	return f.Snapshot().Domain(d.ID)
}

func (f *fixture) reload() {
	f.t.Helper()
	if err := f.Reload(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func TestGeoSplitsVisitors(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {
		d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"ir"}, Unknown: model.UnknownDirect}
	})
	for ip, edge := range map[netip.Addr]bool{iran: true, germany: false, nowhere: false} {
		if got := f.DecideDNS(d, ip); got.Edge != edge {
			t.Errorf("only IR: %s edge = %v, want %v", ip, got.Edge, edge)
		}
		if got := f.DecideHTTP(d, ip); got.Action != ActProxy {
			t.Errorf("a visitor who arrived anyway must be served by default, got %+v", got)
		}
	}

	d.Geo.Mode, d.Geo.Unknown = model.GeoExcept, model.UnknownEdge
	for ip, edge := range map[netip.Addr]bool{iran: false, germany: true, nowhere: true} {
		if got := f.DecideDNS(d, ip); got.Edge != edge {
			t.Errorf("except IR: %s edge = %v, want %v", ip, got.Edge, edge)
		}
	}
}

func TestACMEPullsEverybodyToTheEdge(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {
		d.Aliases = []string{"www.example.com"}
		d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"IR"}}
	})
	f.BeginACME("example.com")
	f.BeginACME("www.example.com")
	f.EndACME("example.com")
	if got := f.DecideDNS(d, germany); !got.Edge || got.Reason != ReasonACME {
		t.Errorf("www is still pending, got %+v", got)
	}
	f.EndACME("www.example.com")
	if got := f.DecideDNS(d, germany); got.Edge {
		t.Errorf("nothing pending, got %+v", got)
	}
	f.BeginACME("example.com")
	f.clock = f.clock.Add(acmeTimeout + time.Second)
	if got := f.DecideDNS(d, germany); got.Edge {
		t.Error("a forgotten challenge must time out")
	}
}

func TestQuotaActions(t *testing.T) {
	quota := func(action string) model.QuotaPolicy {
		return model.QuotaPolicy{Bytes: 1000, Period: model.PeriodMonthly, Action: action, ThrottleKbps: 512}
	}
	t.Run("direct", func(t *testing.T) {
		f := setup(t)
		d := f.add(func(d *model.Domain) { d.Quota = quota(model.OverDirect); d.DirectHost = "direct.example.com" })
		d.Count("IR", 400, 599)
		if got := f.DecideDNS(d, iran); !got.Edge || d.MustStop() {
			t.Fatalf("999 of 1000 bytes used, got %+v", got)
		}
		d.Count("IR", 0, 1)
		if got := f.DecideDNS(d, iran); got.Edge || got.Reason != ReasonQuota {
			t.Errorf("DNS must send visitors away, got %+v", got)
		}
		if got := f.DecideHTTP(d, iran); got.Action != ActProxy || d.MustStop() {
			t.Errorf("visitors with a cached answer are served during the grace period, got %+v", got)
		}
		f.clock = f.clock.Add(Grace)
		if got := f.DecideHTTP(d, iran); got.Action != ActRedirect || !d.MustStop() {
			t.Errorf("after the grace period, got %+v stop=%v", got, d.MustStop())
		}
	})
	t.Run("direct without DNS control", func(t *testing.T) {
		f := setup(t)
		d := f.add(func(d *model.Domain) { d.Mode = model.ModeProxy; d.Quota = quota(model.OverDirect) })
		d.Count("IR", 0, 1000)
		if got := f.DecideHTTP(d, iran); got.Action != ActBlock || got.Status != 503 {
			t.Errorf("no direct host and no DNS to move visitors with, got %+v", got)
		}
		if !d.MustStop() {
			t.Error("running transfers must not outlive the quota")
		}
	})
	t.Run("block", func(t *testing.T) {
		f := setup(t)
		d := f.add(func(d *model.Domain) { d.Quota = quota(model.OverBlock) })
		d.Count("IR", 0, 1000)
		if got := f.DecideHTTP(d, iran); got.Action != ActBlock || !d.MustStop() {
			t.Errorf("got %+v stop=%v", got, d.MustStop())
		}
		if !f.DecideDNS(d, iran).Edge {
			t.Error("the edge has to show the block page")
		}
	})
	t.Run("throttle", func(t *testing.T) {
		f := setup(t)
		d := f.add(func(d *model.Domain) { d.Quota = quota(model.OverThrottle); d.Limits.BandwidthKbps = 9000 })
		if d.SpeedKbps() != 9000 {
			t.Errorf("before: %d", d.SpeedKbps())
		}
		d.Count("IR", 0, 1000)
		if got := f.DecideHTTP(d, iran); got.Action != ActProxy || d.MustStop() || d.SpeedKbps() != 512 {
			t.Errorf("got %+v speed=%d", got, d.SpeedKbps())
		}
	})
	t.Run("only downloads count", func(t *testing.T) {
		f := setup(t)
		s := f.Snapshot().Settings
		s.QuotaCounts = model.CountDown
		if err := f.Store.SaveSettings(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		d := f.add(func(d *model.Domain) { d.Quota = quota(model.OverBlock) })
		d.Count("IR", 5000, 999)
		if d.MustStop() {
			t.Error("uploads must not count")
		}
	})
}

func TestRunningTransfersFollowConfigChanges(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {})
	d.Count("IR", 0, 5000)
	if d.MustStop() {
		t.Fatal("no quota yet")
	}
	upd := d.Domain
	upd.Quota = model.QuotaPolicy{Bytes: 1000, Period: model.PeriodTotal, Action: model.OverBlock}
	if err := f.Store.UpdateDomain(context.Background(), &upd); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if !d.MustStop() {
		t.Error("a transfer started under the old configuration must stop")
	}
	upd.Quota.Bytes = 10000
	if err := f.Store.UpdateDomain(context.Background(), &upd); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if d.MustStop() {
		t.Error("raising the quota must lift the stop")
	}
	if err := f.Store.DeleteDomain(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if !d.MustStop() {
		t.Error("deleted domain must stop")
	}
}

func TestCountersSurviveRestart(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {})
	d.Count("IR", 10, 90)
	d.Done(model.RequestLog{Status: 200, Country: "IR", Cache: "HIT", Bytes: 90})
	d.CountDNS(DNSDecision{Edge: true, Country: "IR"})
	d.CountDNS(DNSDecision{Edge: false, Country: "DE"})
	ctx := context.Background()
	for range 2 { // the second flush must add nothing
		if err := f.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}

	e2, err := New(ctx, f.Store, f.geo, f.log)
	if err != nil {
		t.Fatal(err)
	}
	if got := e2.Snapshot().Domain(d.ID).Used(); got != 100 {
		t.Errorf("used after restart = %d, want 100", got)
	}
	day := f.clock.Unix() / 86400 * 86400
	pts, err := f.Store.Series(ctx, d.ID, day-86400, day+2*86400, 86400, 0)
	if err != nil || len(pts) != 1 || pts[0].BytesOut != 90 || pts[0].Requests != 1 || pts[0].Hits != 1 {
		t.Errorf("series = %+v, %v", pts, err)
	}
	dns, err := f.Store.DNSAnswers(ctx, 0, day, day+86400)
	if err != nil || len(dns) != 2 {
		t.Errorf("dns = %+v, %v", dns, err)
	}
	cc, err := f.Store.Countries(ctx, d.ID, day, day+86400)
	if err != nil || len(cc) != 1 || cc[0].Bytes != 100 || cc[0].Requests != 1 {
		t.Errorf("countries = %+v, %v", cc, err)
	}
}

func TestFailedFlushKeepsCounters(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {})
	d.Count("IR", 0, 70)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.Flush(canceled); err == nil {
		t.Fatal("expected an error")
	}
	d.Count("IR", 0, 30)
	if err := f.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	day := f.clock.Unix() / 86400 * 86400
	cc, _ := f.Store.Countries(context.Background(), d.ID, day, day+86400)
	if len(cc) != 1 || cc[0].Bytes != 100 {
		t.Errorf("countries = %+v", cc)
	}
}

func TestAlertsFireOncePerPeriod(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {
		d.Quota = model.QuotaPolicy{Bytes: 1000, Period: model.Period30Days, Action: model.OverBlock}
	})
	got := make(chan model.Alert, 10)
	f.OnAlert(func(a model.Alert) { got <- a })
	expect := func(kind string) {
		t.Helper()
		if err := f.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case a := <-got:
			if a.Kind != kind {
				t.Errorf("got %s, want %q", a.Kind, kind)
			}
		case <-time.After(100 * time.Millisecond):
			if kind != "" {
				t.Errorf("no %s alert", kind)
			}
		}
	}
	expect("")
	d.Count("", 0, 850)
	expect("quota_warn")
	expect("")
	d.Count("", 0, 850)
	expect("quota_over")
	expect("")
	f.clock = f.clock.Add(31 * 24 * time.Hour)
	expect("")
	if d.Used() != 0 || d.MustStop() {
		t.Errorf("a new period must start empty, used %d", d.Used())
	}
	d.Count("", 0, 850)
	expect("quota_warn")
}

func TestEditingTheScheduleKeepsUsage(t *testing.T) {
	f := setup(t)
	f.clock = time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)
	d := f.add(func(d *model.Domain) {
		d.Quota = model.QuotaPolicy{Bytes: 1000, Period: model.PeriodMonthly, ResetDay: 1, Action: model.OverBlock}
	})
	d.periodStart.Store(f.clock.AddDate(0, 0, -19).Unix()) // it has been here since the 1st
	d.Count("IR", 0, 1000)
	edit := func(change func(*model.Domain)) {
		t.Helper()
		upd := f.Snapshot().Domain(d.ID).Domain
		change(&upd)
		if err := f.Store.UpdateDomain(context.Background(), &upd); err != nil {
			t.Fatal(err)
		}
		f.reload()
		if d.Used() != 1000 {
			t.Errorf("used %d after an edit, want 1000", d.Used())
		}
	}
	edit(func(d *model.Domain) { d.Quota.ResetDay = 15 })
	edit(func(d *model.Domain) { d.Quota.Period = model.PeriodDaily })
	s := f.Snapshot().Settings
	s.Timezone = "UTC"
	if err := f.Store.SaveSettings(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if d.Used() != 1000 {
		t.Error("a new time zone reset the usage")
	}
	f.clock = f.clock.Add(24 * time.Hour)
	f.reload()
	if d.Used() != 0 {
		t.Error("the next day must start empty")
	}
}

func TestPeriods(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		name       string
		q          model.QuotaPolicy
		now        string
		start, end string
	}{
		{"daily", model.QuotaPolicy{Period: "daily"}, "2026-05-10 00:30", "2026-05-10 00:00", "2026-05-11 00:00"},
		{"monthly after reset day", model.QuotaPolicy{Period: "monthly", ResetDay: 5}, "2026-05-10 12:00", "2026-05-05 00:00", "2026-06-05 00:00"},
		{"monthly before reset day", model.QuotaPolicy{Period: "monthly", ResetDay: 28}, "2026-03-10 12:00", "2026-02-28 00:00", "2026-03-28 00:00"},
		{"monthly over new year", model.QuotaPolicy{Period: "monthly", ResetDay: 15}, "2026-01-02 12:00", "2025-12-15 00:00", "2026-01-15 00:00"},
		{"30d", model.QuotaPolicy{Period: "30d"}, "2026-02-15 12:00", "2026-01-31 08:00", "2026-03-02 08:00"},
	} {
		start, end := period(c.q, at(c.now), at("2026-01-01 08:00"), loc)
		if !start.Equal(at(c.start)) || !end.Equal(at(c.end)) {
			t.Errorf("%s: got %s .. %s", c.name, start, end)
		}
	}
}

func TestRoutesAndOriginOrder(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) {
		d.Aliases = []string{"www.example.com"}
		d.Origins = []model.Origin{{Addr: "9.9.9.1"}, {Addr: "9.9.9.2"}, {Addr: "9.9.9.3", Backup: true}}
	})
	ctx := context.Background()
	s := f.Snapshot().Settings
	for _, r := range []model.Record{
		{Name: "api", Type: "A", Content: "8.8.4.4", Proxied: true},
		{Name: "mail", Type: "A", Content: "8.8.4.5"},
	} {
		if err := r.Normalize(&d.Domain, &s); err != nil {
			t.Fatal(err)
		}
		if err := f.Store.SaveRecord(ctx, &d.Domain, &r); err != nil {
			t.Fatal(err)
		}
	}
	f.reload()
	snap := f.Snapshot()
	if r := snap.Route("api.example.com"); r == nil || r.Origins[0].Addr != "8.8.4.4" {
		t.Errorf("proxied record route = %+v", r)
	}
	if snap.Route("mail.example.com") != nil || snap.Route("evil.com") != nil {
		t.Error("only configured hosts may have a route")
	}
	if snap.Zone("a.b.example.com") == nil || snap.Zone("example.org") != nil {
		t.Error("zone lookup")
	}
	if got := snap.Routes(d.ID); len(got) != 3 || got[0].Host != "example.com" {
		t.Errorf("routes = %d", len(got))
	}

	r := snap.Route("example.com")
	f.Health.Set(model.OriginHealth{Addr: "9.9.9.1", Port: 80, Up: false})
	for range 4 {
		o := f.Origins(r)
		if o[0].Addr != "9.9.9.2" || o[1].Addr != "9.9.9.3" || o[2].Addr != "9.9.9.1" {
			t.Fatalf("order = %+v", o)
		}
	}
	if a := f.DirectAddrs(r); len(a) != 1 || a[0].String() != "9.9.9.2" {
		t.Errorf("direct = %v", a)
	}
}

func TestStoreRefusesDuplicates(t *testing.T) {
	f := setup(t)
	d := f.add(func(d *model.Domain) { d.Aliases = []string{"www.example.com"} })
	ctx := context.Background()
	dup := model.Domain{Name: "www.example.com", Mode: model.ModeProxy, Slug: "zzz", Origins: d.Origins}
	if err := f.Store.CreateDomain(ctx, &dup); err != store.ErrConflict {
		t.Errorf("alias taken by another domain: %v", err)
	}
	if list, _ := f.Store.Domains(ctx); len(list) != 1 {
		t.Errorf("the failed insert left %d domains", len(list))
	}
	a := model.Record{Name: "x", Type: "A", Content: "8.8.8.8", TTL: 60}
	if err := f.Store.SaveRecord(ctx, &d.Domain, &a); err != nil {
		t.Fatal(err)
	}
	c := model.Record{Name: "x", Type: "CNAME", Content: "a.b", TTL: 60}
	if err := f.Store.SaveRecord(ctx, &d.Domain, &c); err != store.ErrConflict {
		t.Errorf("CNAME next to an A record: %v", err)
	}
}
