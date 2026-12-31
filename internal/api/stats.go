package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

// span is a reporting period cut into buckets. All times are unix seconds.
type span struct {
	name   string
	prev   int64   // start of the equally long period before
	starts []int64 // of each bucket
	end    int64
	step   int64 // nominal: a local day can have 23 or 25 hours
}

// newSpan returns the period called name that ends with the current bucket.
func newSpan(name string, now time.Time, loc *time.Location) (span, bool) {
	if name == "24h" {
		const hour, n = 3600, 24
		current := now.Unix() / hour * hour
		sp := span{name: name, step: hour, end: current + hour, prev: current + hour - 2*n*hour}
		for i := range int64(n) {
			sp.starts = append(sp.starts, sp.end-(n-i)*hour)
		}
		return sp, true
	}
	days := map[string]int{"7d": 7, "30d": 30, "90d": 90}[name]
	if days == 0 {
		return span{}, false
	}
	return daySpan(name, now.In(loc).AddDate(0, 0, 1-days), days, loc), true
}

// daySpan returns days local days, starting with the date of first.
func daySpan(name string, first time.Time, days int, loc *time.Location) span {
	y, m, d := first.Date()
	day := func(offset int) int64 { return dayStart(y, m, d+offset, loc).Unix() }
	sp := span{name: name, step: 86400, end: day(days), prev: day(-days)}
	for i := range days {
		sp.starts = append(sp.starts, day(i))
	}
	return sp
}

// customSpan returns the days from one date to another, both included.
func customSpan(from, to string, loc *time.Location) (span, bool) {
	first, err1 := time.Parse(time.DateOnly, from)
	last, err2 := time.Parse(time.DateOnly, to)
	days := int(last.Sub(first)/(24*time.Hour)) + 1
	if err1 != nil || err2 != nil || first.Year() < 1970 || last.Before(first) || days > 366 {
		return span{}, false
	}
	return daySpan("custom", first, days, loc), true
}

// dayStart returns the first instant of a local day. That is not midnight where
// the clocks skip it, as in Santiago in spring; time.Date may then return an
// hour of the day before.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if t.Day() != time.Date(y, m, d, 12, 0, 0, 0, loc).Day() {
		_, t = t.ZoneBounds() // the day starts with the change
	}
	return t
}

type statsView struct {
	Range     string               `json:"range"`
	From      int64                `json:"from"`
	To        int64                `json:"to"`
	Step      int64                `json:"step"`
	Series    []model.HourPoint    `json:"series"`
	Totals    model.HourPoint      `json:"totals"`
	Previous  model.HourPoint      `json:"previous"`
	Countries []model.CountryPoint `json:"countries"`
	DNS       []model.DNSPoint     `json:"dns"`
}

// traffic sorts the stored hours into the buckets of sp. An hour belongs to the
// bucket that contains its start: Tehran's midnight is in the middle of one.
func (s *server) traffic(ctx context.Context, domainID int64, sp span) (series []model.HourPoint, totals, previous model.HourPoint, err error) {
	hours, err := s.Engine.Store.Series(ctx, domainID, sp.prev, sp.end, 3600, 0)
	if err != nil {
		return nil, totals, previous, err
	}
	series = make([]model.HourPoint, len(sp.starts))
	for i, at := range sp.starts {
		series[i].At = at
	}
	for _, h := range hours {
		i, exact := slices.BinarySearch(sp.starts, h.At)
		if !exact {
			i--
		}
		if i < 0 {
			addPoint(&previous, h)
			continue
		}
		addPoint(&series[i], h)
		addPoint(&totals, h)
	}
	return series, totals, previous, nil
}

func addPoint(sum *model.HourPoint, p model.HourPoint) {
	sum.BytesIn += p.BytesIn
	sum.BytesOut += p.BytesOut
	sum.Requests += p.Requests
	sum.Hits += p.Hits
	sum.HitBytes += p.HitBytes
	sum.Err4xx += p.Err4xx
	sum.Err5xx += p.Err5xx
}

// stats reports on one domain, or on all of them for domainID 0.
func (s *server) stats(ctx context.Context, domainID int64, sp span) (v statsView, err error) {
	v = statsView{Range: sp.name, From: sp.starts[0], To: sp.end, Step: sp.step}
	if v.Series, v.Totals, v.Previous, err = s.traffic(ctx, domainID, sp); err != nil {
		return v, err
	}
	from, to := s.utcDays(sp)
	if v.Countries, err = s.Engine.Store.Countries(ctx, domainID, from, to); err != nil {
		return v, err
	}
	v.DNS, err = s.Engine.Store.DNSAnswers(ctx, domainID, from, to)
	return v, err
}

// utcDays returns the days that fit sp best: countries are stored per UTC day.
// A period that is still running includes the current one.
func (s *server) utcDays(sp span) (from, to int64) {
	closest := func(t int64) int64 { return (t + 43200) / 86400 * 86400 }
	if sp.end > s.now().Unix() {
		return closest(sp.starts[0]), sp.end
	}
	return closest(sp.starts[0]), closest(sp.end)
}

// span reads the range parameter, 24h by default.
func (s *server) span(c *call) (span, error) {
	name := c.r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	set := s.Engine.Snapshot().Settings
	sp, ok := newSpan(name, s.now(), set.Location())
	if !ok {
		return sp, errBadJSON
	}
	return sp, nil
}

func (s *server) domainStats(c *call) error {
	_, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	sp, err := s.span(c)
	if err != nil {
		return err
	}
	v, err := s.stats(c.ctx(), ds.ID, sp)
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, v)
}

// countsView counts domains. Each is in exactly one of Active, OverQuota,
// Expired and Disabled; the last three fields are problems on top of that.
type countsView struct {
	Domains     int `json:"domains"`
	Active      int `json:"active"`
	OverQuota   int `json:"over_quota"`
	Expired     int `json:"expired"`
	Disabled    int `json:"disabled"`
	DNSWrong    int `json:"dns_wrong"`
	CertsFailed int `json:"certs_failed"`
	OriginsDown int `json:"origins_down"`
}

func (s *server) counts() countsView {
	snap, now := s.Engine.Snapshot(), s.now()
	v := countsView{Domains: len(snap.Domains)}
	for _, ds := range snap.Domains {
		switch state := ds.State(now); {
		case state == "active":
			v.Active++
		case state == "disabled":
			v.Disabled++
		case ds.ExpiresAt != 0 && now.Unix() >= ds.ExpiresAt: // possibly "throttled"
			v.Expired++
		default:
			v.OverQuota++
		}
		if s.Checker.DNSStatus(ds.ID).State == "wrong" {
			v.DNSWrong++
		}
		if slices.ContainsFunc(s.Certs.Status(&ds.Domain, servedHosts(snap, ds.ID)),
			func(c model.CertStatus) bool { return c.State == "failed" }) {
			v.CertsFailed++
		}
		if slices.ContainsFunc(ds.Origins,
			func(o model.Origin) bool { return !s.Engine.Health.Up(o.Addr, ds.OriginPort(o)) }) {
			v.OriginsDown++
		}
	}
	return v
}

type overviewView struct {
	statsView
	Top    []model.DomainTotal `json:"top"`
	Counts countsView          `json:"counts"`
}

func (s *server) overview(c *call) error {
	sp, err := s.span(c)
	if err != nil {
		return err
	}
	v := overviewView{Counts: s.counts()}
	if v.statsView, err = s.stats(c.ctx(), 0, sp); err != nil {
		return err
	}
	if v.Top, err = s.Engine.Store.TopDomains(c.ctx(), v.From, v.To, 10); err != nil {
		return err
	}
	return c.json(http.StatusOK, v)
}

type reportRow struct {
	DomainID int64           `json:"domain_id"`
	Name     string          `json:"name"`
	Totals   model.HourPoint `json:"totals"`
	Edge     int64           `json:"edge"`
	Direct   int64           `json:"direct"`
}

type reportView struct {
	statsView
	Domains []reportRow `json:"domains"`
}

// report covers any days still on record, for all domains or a single one.
func (s *server) report(c *call) error {
	q, snap := c.r.URL.Query(), s.Engine.Snapshot()
	sp, ok := customSpan(q.Get("from"), q.Get("to"), snap.Settings.Location())
	if !ok {
		return errBadJSON
	}
	var id int64
	if text := q.Get("domain"); text != "" {
		id, _ = strconv.ParseInt(text, 10, 64)
		if snap.Domain(id) == nil {
			return store.ErrNotFound
		}
	}
	v := reportView{Domains: []reportRow{}}
	var err error
	if v.statsView, err = s.stats(c.ctx(), id, sp); err != nil {
		return err
	}
	if sp.prev < s.now().Add(-engine.KeepStats).Unix() {
		v.Previous = model.HourPoint{} // partly deleted by now, so nothing to compare with
	}
	traffic, err := s.Engine.Store.DomainTraffic(c.ctx(), v.From, v.To)
	if err != nil {
		return err
	}
	from, to := s.utcDays(sp)
	answers, err := s.Engine.Store.DomainAnswers(c.ctx(), from, to)
	if err != nil {
		return err
	}
	for _, ds := range snap.Domains {
		if id == 0 || id == ds.ID {
			a := answers[ds.ID]
			v.Domains = append(v.Domains, reportRow{ds.ID, ds.Name, traffic[ds.ID], a.Edge, a.Direct})
		}
	}
	slices.SortStableFunc(v.Domains, func(a, b reportRow) int {
		return cmp.Or(cmp.Compare(b.Totals.BytesIn+b.Totals.BytesOut, a.Totals.BytesIn+a.Totals.BytesOut), strings.Compare(a.Name, b.Name))
	})
	return c.json(http.StatusOK, v)
}

func (s *server) live(c *call) error {
	domains := map[string]engine.Rate{}
	for _, ds := range s.Engine.Snapshot().Domains {
		domains[strconv.FormatInt(ds.ID, 10)] = ds.Rate()
	}
	return c.json(http.StatusOK, map[string]any{"samples": s.Engine.Live(), "domains": domains})
}
