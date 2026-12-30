package api

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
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
	y, m, d := now.In(loc).Date()
	day := func(offset int) int64 { return dayStart(y, m, d+offset, loc).Unix() }
	sp := span{name: name, step: 86400, end: day(1), prev: day(1 - 2*days)}
	for i := range days {
		sp.starts = append(sp.starts, day(1-days+i))
	}
	return sp, true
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
	// Countries are stored per UTC day: start with the one closest to the period.
	from := (v.From + 43200) / 86400 * 86400
	if v.Countries, err = s.Engine.Store.Countries(ctx, domainID, from, v.To); err != nil {
		return v, err
	}
	v.DNS, err = s.Engine.Store.DNSAnswers(ctx, domainID, from, v.To)
	return v, err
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

func (s *server) live(c *call) error {
	domains := map[string]engine.Rate{}
	for _, ds := range s.Engine.Snapshot().Domains {
		domains[strconv.FormatInt(ds.ID, 10)] = ds.Rate()
	}
	return c.json(http.StatusOK, map[string]any{"samples": s.Engine.Live(), "domains": domains})
}
