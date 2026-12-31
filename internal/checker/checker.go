// Package checker watches the outside world: whether the customers' DNS points
// here and whether their origins answer.
package checker

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

const (
	dnsWorkers    = 8
	originWorkers = 64
	// checkNowLimit bounds CheckNow; somebody is waiting for it.
	checkNowLimit = 14 * time.Second
)

// Checker implements ports.Checker.
type Checker struct {
	e   *engine.Engine
	log *slog.Logger

	// Replaced by tests.
	servers     []string // resolvers, host:port
	nsPort      string   // of everybody else's name servers
	lookupIP    func(ctx context.Context, host string) ([]netip.Addr, error)
	dial        func(ctx context.Context, addrs []netip.Addr, port int) error
	settled     time.Duration // between checks of a domain that is fine
	unsettled   time.Duration // and of one that is not, during the first hour
	originEvery time.Duration
	tick        time.Duration

	answered atomic.Int32  // index of the resolver that answered last
	wake     chan struct{} // the configuration was reloaded
	reloaded chan struct{} // and Run has seen it
	onChange func()

	mu      sync.RWMutex
	seen    *engine.Snapshot
	domains map[int64]*domain
	fails   map[string]int // consecutive failures per origin
}

// domain is the state of one domain's DNS checks.
type domain struct {
	job
	results   map[string]hostResult
	checkedAt int64
	changedAt time.Time
	next      time.Time
	running   bool
}

// job is what a DNS check needs to know.
type job struct {
	id    int64
	name  string
	want  expectation
	hosts []string
}

// New returns a Checker; Run starts it.
func New(e *engine.Engine, log *slog.Logger) *Checker {
	c := &Checker{e: e, log: log,
		servers: resolvers(), nsPort: "53",
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial:    dialAny,
		settled: 10 * time.Minute, unsettled: time.Minute, originEvery: 30 * time.Second, tick: time.Second,
		wake: make(chan struct{}, 1), reloaded: make(chan struct{}, 1), domains: map[int64]*domain{}, fails: map[string]int{}}
	e.OnReload(func(*engine.Snapshot) { signal(c.wake) })
	return c
}

// signal wakes the reader of ch unless that is about to happen anyway.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// OnChange sets fn to be called whenever HostOK starts to answer differently
// for some host. Call it before Run.
func (c *Checker) OnChange(fn func()) { c.onChange = fn }

// Run checks until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { c.watchOrigins(ctx) })
	wg.Go(func() { c.watchNewOrigins(ctx) })

	slots := make(chan struct{}, dnsWorkers)
	tick := time.NewTicker(c.tick)
	defer tick.Stop()
	for {
		c.reconcile()
		for _, j := range c.due(cap(slots) - len(slots)) {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				c.checkDNS(ctx, j)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-tick.C:
		}
	}
}

// reconcile follows configuration changes. Results that say nothing about the
// current configuration are forgotten.
func (c *Checker) reconcile() {
	c.mu.Lock()
	snap := c.e.Snapshot()
	if snap == c.seen {
		c.mu.Unlock()
		return
	}
	c.seen = snap
	now := time.Now()
	flipped := false
	jobs := map[int64]job{}
	if j := serverJob(&snap.Settings); len(j.hosts) > 0 {
		jobs[j.id] = j
	}
	for _, d := range snap.Domains {
		jobs[d.ID] = newJob(snap, d)
	}
	for id, st := range c.domains {
		if _, ok := jobs[id]; !ok {
			delete(c.domains, id)
			flipped = flipped || st.anyOK()
		}
	}
	for id, j := range jobs {
		st := c.domains[id]
		if st == nil || st.want != j.want {
			flipped = flipped || (st != nil && st.anyOK())
			st = &domain{results: map[string]hostResult{}, changedAt: now}
			c.domains[id] = st
		} else if !slices.Equal(st.hosts, j.hosts) {
			st.changedAt, st.next = now, time.Time{}
			maps.DeleteFunc(st.results, func(h string, _ hostResult) bool { return !slices.Contains(j.hosts, h) })
		}
		st.job = j
	}
	c.mu.Unlock()
	signal(c.reloaded)
	if flipped {
		c.changed()
	}
}

func (d *domain) anyOK() bool {
	for _, r := range d.results {
		if d.accepts(r) {
			return true
		}
	}
	return false
}

// accepts reports whether a host with this result can get a certificate. The
// panel may be reached in ways only its owner knows, for example through a
// proxy, so any address will do for the server's own names.
func (d *domain) accepts(r hostResult) bool {
	return r.OK || (d.id == model.ServerID && len(r.Found) > 0)
}

func (c *Checker) changed() {
	if c.onChange != nil {
		c.onChange()
	}
}

// due marks up to n domains whose check is due as running and returns them.
func (c *Checker) due(n int) []job {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []job
	for _, st := range c.domains {
		if len(out) >= n {
			break
		}
		if !st.running && !now.Before(st.next) {
			st.running = true
			out = append(out, st.job)
		}
	}
	return out
}

// checkDNS checks one domain and stores the result.
func (c *Checker) checkDNS(ctx context.Context, j job) {
	results := c.ask(ctx, j)
	now := time.Now()

	c.mu.Lock()
	st := c.domains[j.id]
	if st == nil || st.want != j.want { // changed meanwhile and due again
		c.mu.Unlock()
		return
	}
	st.running = false
	flipped, fine, complete := false, true, true
	for _, h := range st.hosts {
		r, asked := results[h]
		if !asked { // added meanwhile
			complete = false
			continue
		}
		old, known := st.results[h]
		if r.temporary() && known && !old.temporary() {
			// The resolvers failed, which says nothing about the domain.
			failure := r.Error
			r = old
			r.Error = failure
		}
		if r.OK != old.OK || st.accepts(r) != st.accepts(old) {
			flipped = true
			if known {
				c.log.Info("the DNS of a host changed", "host", h, "points_here", r.OK, "found", r.Found, "error", r.Error)
			}
		}
		fine = fine && r.OK && r.Error == ""
		st.results[h] = r
	}
	st.checkedAt = now.Unix()
	if complete {
		wait := c.settled
		if !fine && now.Sub(st.changedAt) < time.Hour {
			wait = c.unsettled
		}
		st.next = now.Add(wait*9/10 + rand.N(wait/5+1))
	}
	c.mu.Unlock()
	if flipped {
		c.changed()
	}
}

// HostOK reports whether the last check found host pointing here, or for one of
// the server's own names, pointing anywhere.
func (c *Checker) HostOK(domainID int64, host string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d := c.domains[domainID]
	return d != nil && d.accepts(d.results[host])
}

// DNSStatus implements ports.Checker.
func (c *Checker) DNSStatus(domainID int64) model.DNSStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := model.DNSStatus{State: "unknown", Hosts: []model.DNSHost{}}
	d := c.domains[domainID]
	if d == nil {
		return out
	}
	out.CheckedAt = d.checkedAt
	var results []hostResult
	for _, h := range d.hosts {
		r, ok := d.results[h]
		if !ok {
			out.Hosts = append(out.Hosts, model.DNSHost{Host: h, Found: []string{}})
			continue
		}
		results = append(results, r)
		out.Hosts = append(out.Hosts, r.DNSHost)
	}
	out.State = summary(results)
	return out
}

// CheckNow implements ports.Checker.
func (c *Checker) CheckNow(ctx context.Context, domainID int64) (model.DNSStatus, error) {
	c.reconcile()
	snap := c.e.Snapshot()
	var j job
	var watched []origin
	if d := snap.Domain(domainID); d != nil {
		j, watched = newJob(snap, d), origins(snap, d)
	} else if domainID == model.ServerID {
		j = serverJob(&snap.Settings)
	} else {
		return model.DNSStatus{}, fmt.Errorf("domain %d: %w", domainID, store.ErrNotFound)
	}
	ctx, cancel := context.WithTimeout(ctx, checkNowLimit)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { c.checkDNS(ctx, j) })
	for _, o := range watched {
		wg.Go(func() {
			// Whoever asks wants to hear about a dead origin now, not after
			// the next round confirms it.
			if !c.checkOrigin(ctx, o) {
				c.checkOrigin(ctx, o)
			}
		})
	}
	wg.Wait()
	return c.DNSStatus(domainID), nil
}
