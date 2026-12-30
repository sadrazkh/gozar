package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gozar/internal/model"
)

const (
	flushEvery  = 5 * time.Second
	keepStats   = 400 * 24 * time.Hour
	recentSize  = 200
	liveSeconds = 120
	acmeTimeout = 10 * time.Minute
)

// Runtime is the part of a domain that survives configuration changes: its
// counters and recent requests. All methods are safe for concurrent use.
type Runtime struct {
	e   *Engine
	id  int64
	cur atomic.Pointer[DomainState] // nil once the domain is deleted

	usedIn, usedOut     atomic.Int64
	periodStart, anchor atomic.Int64
	alertLevel          atomic.Int64
	overSince           atomic.Int64 // when the quota ran out, 0 = it has not

	conns                      atomic.Int64
	totalIn, totalOut, totalRq atomic.Int64 // since start, for live rates

	mu        sync.Mutex
	delta     model.HourPoint
	countries map[string]*model.CountryPoint
	dns       map[string]*model.DNSPoint
	recent    []model.RequestLog // ring
	recentAt  int
	acme      map[string]time.Time // host -> give up at
	rate      Rate
	lastIn    int64
	lastOut   int64
	lastRq    int64
}

func newRuntime(e *Engine, id int64, u model.Usage) *Runtime {
	r := &Runtime{e: e, id: id, countries: map[string]*model.CountryPoint{},
		dns: map[string]*model.DNSPoint{}, acme: map[string]time.Time{}}
	r.usedIn.Store(u.BytesIn)
	r.usedOut.Store(u.BytesOut)
	r.periodStart.Store(u.PeriodStart)
	r.anchor.Store(u.Anchor)
	r.alertLevel.Store(int64(u.AlertLevel))
	return r
}

// Count adds traffic as it happens. in is visitor to edge, out edge to visitor.
func (r *Runtime) Count(country string, in, out int64) {
	if in == 0 && out == 0 {
		return
	}
	r.usedIn.Add(in)
	r.usedOut.Add(out)
	r.totalIn.Add(in)
	r.totalOut.Add(out)
	r.mu.Lock()
	r.delta.BytesIn += in
	r.delta.BytesOut += out
	r.country(country).Bytes += in + out
	r.mu.Unlock()
	r.markOver()
}

// Done records a finished request whose bytes were already counted.
func (r *Runtime) Done(l model.RequestLog) {
	r.totalRq.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delta.Requests++
	if l.Cache == "HIT" {
		r.delta.Hits++
		r.delta.HitBytes += l.Bytes
	}
	switch l.Status / 100 {
	case 4:
		r.delta.Err4xx++
	case 5:
		r.delta.Err5xx++
	}
	r.country(l.Country).Requests++
	if len(r.recent) < recentSize {
		r.recent = append(r.recent, l)
		return
	}
	r.recent[r.recentAt] = l
	r.recentAt = (r.recentAt + 1) % recentSize
}

// CountDNS records one answer of our DNS server.
func (r *Runtime) CountDNS(d DNSDecision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.dns[d.Country]
	if p == nil {
		p = &model.DNSPoint{Country: d.Country}
		r.dns[d.Country] = p
	}
	if d.Edge {
		p.Edge++
	} else {
		p.Direct++
	}
}

func (r *Runtime) country(c string) *model.CountryPoint {
	p := r.countries[c]
	if p == nil {
		p = &model.CountryPoint{Country: c}
		r.countries[c] = p
	}
	return p
}

// Open counts a connection or request in progress. It returns false, without
// counting, when the domain's MaxConns is reached. Call Close after a true.
func (r *Runtime) Open() bool {
	n := r.conns.Add(1)
	if d := r.cur.Load(); d != nil && d.Limits.MaxConns > 0 && n > int64(d.Limits.MaxConns) {
		r.conns.Add(-1)
		return false
	}
	return true
}

// Close ends what Open started.
func (r *Runtime) Close() { r.conns.Add(-1) }

// Recent returns the latest requests, newest first.
func (r *Runtime) Recent() []model.RequestLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.recent)
	out := make([]model.RequestLog, 0, n)
	for i := range n {
		out = append(out, r.recent[(r.recentAt+n-1-i)%n])
	}
	return out
}

// Used returns the bytes counted against the quota.
func (r *Runtime) Used() int64 {
	used := r.usedOut.Load()
	if d := r.cur.Load(); d == nil || d.settings.QuotaCounts != model.CountDown {
		used += r.usedIn.Load()
	}
	return used
}

// Usage returns the counters of the current period.
func (r *Runtime) Usage() model.Usage {
	return model.Usage{DomainID: r.id, Anchor: r.anchor.Load(), PeriodStart: r.periodStart.Load(),
		BytesIn: r.usedIn.Load(), BytesOut: r.usedOut.Load(), AlertLevel: int(r.alertLevel.Load())}
}

// PeriodEnd returns when the counters reset next, 0 for never.
func (r *Runtime) PeriodEnd() int64 {
	d := r.cur.Load()
	if d == nil {
		return 0
	}
	_, end := period(d.Quota, r.e.now(), time.Unix(r.anchor.Load(), 0), d.settings.Location())
	if end.IsZero() {
		return 0
	}
	return end.Unix()
}

// ResetUsage starts a new period now, e.g. when a customer renews.
func (r *Runtime) ResetUsage() {
	now := r.e.now()
	r.anchor.Store(now.Unix())
	r.startPeriod(now)
}

func (r *Runtime) startPeriod(at time.Time) {
	r.usedIn.Store(0)
	r.usedOut.Store(0)
	r.periodStart.Store(at.Unix())
	r.alertLevel.Store(r.alertLevel.Load() & alertExpired)
	r.overSince.Store(0)
}

func (r *Runtime) markOver() {
	if d := r.cur.Load(); d != nil && d.quotaUsed() {
		r.overSince.CompareAndSwap(0, r.e.now().Unix())
	}
}

// refresh rolls the quota period over and settles overSince after a change.
func (r *Runtime) refresh(now time.Time) {
	d := r.cur.Load()
	if d == nil {
		return
	}
	start, _ := period(d.Quota, now, time.Unix(r.anchor.Load(), 0), d.settings.Location())
	if start.Unix() > r.periodStart.Load() {
		r.startPeriod(start)
	}
	if d.quotaUsed() {
		r.markOver()
	} else {
		r.overSince.Store(0)
	}
}

// rebase adopts new period rules without treating them as a new period: moving
// the reset day or the time zone must not give traffic away.
func (r *Runtime) rebase(now time.Time, prev *DomainState) {
	d := r.cur.Load()
	if d.Quota.Period == prev.Quota.Period && d.Quota.ResetDay == prev.Quota.ResetDay &&
		d.settings.Timezone == prev.settings.Timezone {
		return
	}
	start, _ := period(d.Quota, now, time.Unix(r.anchor.Load(), 0), d.settings.Location())
	r.periodStart.Store(max(r.periodStart.Load(), start.Unix()))
}

// period returns the bounds of the quota period containing now. start is never
// before anchor's own period; end is zero for PeriodTotal.
func period(q model.QuotaPolicy, now, anchor time.Time, loc *time.Location) (start, end time.Time) {
	now = now.In(loc)
	switch q.Period {
	case model.PeriodDaily:
		start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 0, 1)
	case model.Period30Days:
		const length = 30 * 24 * time.Hour
		n := max(now.Sub(anchor)/length, 0)
		start = anchor.Add(n * length)
		return start, start.Add(length)
	case model.PeriodTotal:
		return anchor, time.Time{}
	default:
		day := max(q.ResetDay, 1)
		start = time.Date(now.Year(), now.Month(), day, 0, 0, 0, 0, loc)
		if start.After(now) {
			start = start.AddDate(0, -1, 0)
		}
		return start, start.AddDate(0, 1, 0)
	}
}

// ---- certificates in progress

// BeginACME makes DNS send everybody to the edge while host is being verified
// by a certificate authority.
func (e *Engine) BeginACME(host string) { e.setACME(host, true) }

// EndACME ends what BeginACME started. It is safe to call without one.
func (e *Engine) EndACME(host string) { e.setACME(host, false) }

func (e *Engine) setACME(host string, on bool) {
	rt := e.Snapshot().Route(host)
	if rt == nil {
		return
	}
	r := rt.Domain.Runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	if on {
		r.acme[host] = e.now().Add(acmeTimeout)
	} else {
		delete(r.acme, host)
	}
}

func (r *Runtime) acmePending(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, until := range r.acme {
		if now.Before(until) {
			return true
		}
	}
	return false
}

// ---- live rates

// Rate is the current speed of a domain or of the whole server.
type Rate struct {
	InBps  int64 `json:"in_bps"` // bits per second
	OutBps int64 `json:"out_bps"`
	RPS    int64 `json:"rps"`
	Conns  int64 `json:"conns"`
}

// Sample is one second of the whole server.
type Sample struct {
	At int64 `json:"at"`
	Rate
}

type live struct {
	mu      sync.Mutex
	samples []Sample
}

// Rate returns the domain's speed over the last second.
func (r *Runtime) Rate() Rate {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.rate
	v.Conns = r.conns.Load()
	return v
}

// Live returns up to two minutes of per-second samples, oldest first.
func (e *Engine) Live() []Sample {
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	return append([]Sample{}, e.live.samples...)
}

func (e *Engine) sample(now time.Time) {
	total := Sample{At: now.Unix()}
	for _, d := range e.Snapshot().Domains {
		r := d.Runtime
		in, out, rq := r.totalIn.Load(), r.totalOut.Load(), r.totalRq.Load()
		r.mu.Lock()
		r.rate = Rate{InBps: (in - r.lastIn) * 8, OutBps: (out - r.lastOut) * 8, RPS: rq - r.lastRq}
		r.lastIn, r.lastOut, r.lastRq = in, out, rq
		total.InBps += r.rate.InBps
		total.OutBps += r.rate.OutBps
		total.RPS += r.rate.RPS
		r.mu.Unlock()
		total.Conns += r.conns.Load()
	}
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	e.live.samples = append(e.live.samples, total)
	if n := len(e.live.samples); n > liveSeconds {
		e.live.samples = append(e.live.samples[:0], e.live.samples[n-liveSeconds:]...)
	}
}

// ---- persistence and alerts

// Run samples, flushes and raises alerts until ctx ends, then flushes one last
// time.
func (e *Engine) Run(ctx context.Context) {
	second := time.NewTicker(time.Second)
	defer second.Stop()
	flush := time.NewTicker(flushEvery)
	defer flush.Stop()
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := e.Flush(final); err != nil {
				e.log.Error("final traffic flush failed, up to 5s of counters lost", "err", err)
			}
			return
		case <-second.C:
			e.sample(e.now())
		case <-flush.C:
			if err := e.Flush(ctx); err != nil && ctx.Err() == nil {
				e.log.Error("traffic flush failed, will retry", "err", err)
			}
		case <-prune.C:
			if err := e.Store.Prune(ctx, e.now().Add(-keepStats).Unix()); err != nil {
				e.log.Error("pruning old statistics failed", "err", err)
			}
		}
	}
}

// Flush rolls periods over, writes the counters to the store and raises
// alerts. Counters stay in memory when the store fails.
func (e *Engine) Flush(ctx context.Context) error {
	now := e.now()
	domains := e.Snapshot().Domains
	batch := make([]model.TrafficDelta, 0, len(domains))
	for _, d := range domains {
		d.refresh(now)
		e.alert(d, now)
		batch = append(batch, d.take(now))
	}
	err := e.Store.Flush(ctx, batch)
	if err != nil {
		for i, d := range domains {
			d.putBack(batch[i])
		}
	}
	return err
}

func (r *Runtime) take(now time.Time) model.TrafficDelta {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := model.TrafficDelta{DomainID: r.id, Hour: r.delta, Day: now.Unix() / 86400 * 86400, Usage: r.Usage()}
	t.Hour.At = now.Unix() / 3600 * 3600
	for _, c := range r.countries {
		t.Countries = append(t.Countries, *c)
	}
	for _, c := range r.dns {
		t.DNS = append(t.DNS, *c)
	}
	r.delta = model.HourPoint{}
	clear(r.countries)
	clear(r.dns)
	return t
}

func (r *Runtime) putBack(t model.TrafficDelta) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := t.Hour
	r.delta.BytesIn += h.BytesIn
	r.delta.BytesOut += h.BytesOut
	r.delta.Requests += h.Requests
	r.delta.Hits += h.Hits
	r.delta.HitBytes += h.HitBytes
	r.delta.Err4xx += h.Err4xx
	r.delta.Err5xx += h.Err5xx
	for _, c := range t.Countries {
		p := r.country(c.Country)
		p.Requests += c.Requests
		p.Bytes += c.Bytes
	}
	for _, c := range t.DNS {
		p := r.dns[c.Country]
		if p == nil {
			p = &model.DNSPoint{Country: c.Country}
			r.dns[c.Country] = p
		}
		p.Edge += c.Edge
		p.Direct += c.Direct
	}
}

// Bits of Usage.AlertLevel: the low two hold the quota level.
const (
	alertWarn    = 1
	alertOver    = 2
	alertQuota   = 3
	alertExpired = 4
)

// alert raises each threshold once per period. The level is recomputed every
// time, so raising a quota arms the alert again.
func (e *Engine) alert(d *DomainState, now time.Time) {
	var level int64
	used, percent := d.Used(), 0
	if d.Quota.Bytes > 0 {
		percent = int(float64(used) / float64(d.Quota.Bytes) * 100)
		switch {
		case used >= d.Quota.Bytes:
			level = alertOver
		case percent >= d.settings.Notify.WarnPercent:
			level = alertWarn
		}
	}
	if d.ExpiresAt != 0 && now.Unix() >= d.ExpiresAt {
		level |= alertExpired
	}
	old := d.alertLevel.Swap(level)

	a := model.Alert{Domain: d.Name, Used: used, Limit: d.Quota.Bytes, Percent: percent, Action: d.Quota.Action, At: now.Unix()}
	var kinds []string
	if level&alertQuota > old&alertQuota {
		kinds = append(kinds, map[int64]string{alertWarn: "quota_warn", alertOver: "quota_over"}[level&alertQuota])
	}
	if level&alertExpired > old&alertExpired {
		kinds = append(kinds, "expired")
	}
	if len(kinds) == 0 {
		return
	}
	e.mu.Lock()
	fn := e.alerts
	e.mu.Unlock()
	if fn == nil {
		return
	}
	for _, k := range kinds {
		a.Kind = k
		go fn(a)
	}
}
