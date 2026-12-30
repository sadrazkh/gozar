// Package engine is the shared brain of the DNS server and the edge proxy: the
// current configuration compiled for fast lookups, the decision of where a
// visitor goes, and the live traffic counters.
package engine

import (
	"cmp"
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gozar/internal/model"
	"gozar/internal/store"
)

// Locator maps addresses to countries. geo.DB implements it.
type Locator interface {
	// Country returns an upper-case ISO code, or "" when unknown.
	Country(netip.Addr) string
	// SetOverrides replaces the networks pinned by the admin.
	SetOverrides([]model.GeoOverride)
}

// Engine holds the state shared by all subsystems.
type Engine struct {
	Store  *store.Store
	Health *Health

	geo    Locator
	log    *slog.Logger
	now    func() time.Time
	snap   atomic.Pointer[Snapshot]
	mu     sync.Mutex // serialises Reload and guards runtimes and hooks
	rts    map[int64]*Runtime
	hooks  []func(*Snapshot)
	alerts func(model.Alert)
	live   live
	rr     atomic.Uint64
}

// Snapshot is an immutable view of the configuration. Hold one for the length
// of a request; never modify it.
type Snapshot struct {
	Settings model.Settings
	Domains  []*DomainState // sorted by name
	byID     map[int64]*DomainState
	hosts    map[string]*Route
	routes   map[int64][]*Route // by domain, its own name first
	slugs    map[string]*Route
	zones    map[string]*DomainState
}

// DomainState is a domain as compiled into a snapshot.
type DomainState struct {
	model.Domain
	*Runtime
	Records []model.Record // ModeNS only

	settings       *model.Settings
	blockedCIDRs   []netip.Prefix
	geoCountries   map[string]bool
	blockedCountry map[string]bool
}

// Route is one served hostname with the origins behind it.
type Route struct {
	Host    string
	Domain  *DomainState
	Origins []model.Origin
}

// New loads the configuration. Call Run to start the counters.
func New(ctx context.Context, st *store.Store, geo Locator, log *slog.Logger) (*Engine, error) {
	e := &Engine{Store: st, Health: newHealth(), geo: geo, log: log, now: time.Now, rts: map[int64]*Runtime{}}
	return e, e.Reload(ctx)
}

// Now is the engine's clock.
func (e *Engine) Now() time.Time { return e.now() }

// OnReload registers fn to run after every Reload, in registration order. fn
// must return quickly.
func (e *Engine) OnReload(fn func(*Snapshot)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hooks = append(e.hooks, fn)
}

// OnAlert sets the receiver of quota and expiry alerts. It is called on its own
// goroutine.
func (e *Engine) OnAlert(fn func(model.Alert)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.alerts = fn
}

// Snapshot returns the current configuration.
func (e *Engine) Snapshot() *Snapshot { return e.snap.Load() }

// Country locates an address.
func (e *Engine) Country(ip netip.Addr) string { return e.geo.Country(ip.Unmap()) }

// Reload recompiles the configuration from the store. Call it after every
// change. Counters survive it.
func (e *Engine) Reload(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	settings, err := e.Store.Settings(ctx)
	if err != nil {
		return err
	}
	domains, err := e.Store.Domains(ctx)
	if err != nil {
		return err
	}
	records, err := e.Store.Records(ctx, 0)
	if err != nil {
		return err
	}
	usages, err := e.Store.Usages(ctx)
	if err != nil {
		return err
	}

	s := &Snapshot{
		Settings: settings,
		byID:     make(map[int64]*DomainState, len(domains)),
		hosts:    make(map[string]*Route),
		routes:   make(map[int64][]*Route, len(domains)),
		slugs:    make(map[string]*Route),
		zones:    make(map[string]*DomainState),
	}
	for _, d := range domains {
		rt := e.rts[d.ID]
		if rt == nil {
			rt = newRuntime(e, d.ID, usages[d.ID])
			e.rts[d.ID] = rt
		}
		ds := &DomainState{Domain: d, Runtime: rt, settings: &s.Settings,
			geoCountries: set(d.Geo.Countries), blockedCountry: set(d.Limits.BlockedCountries)}
		for _, c := range d.Limits.BlockedCIDRs {
			if p, err := model.ParsePrefix(c); err == nil {
				ds.blockedCIDRs = append(ds.blockedCIDRs, p)
			}
		}
		s.Domains = append(s.Domains, ds)
		s.byID[d.ID] = ds
		for _, h := range d.Hosts() {
			s.hosts[h] = &Route{Host: h, Domain: ds, Origins: d.Origins}
		}
		switch d.Mode {
		case model.ModeCNAME:
			s.slugs[d.Slug] = s.hosts[d.Name]
		case model.ModeNS:
			s.zones[d.Name] = ds
		}
	}
	for _, r := range records {
		ds := s.byID[r.DomainID]
		if ds == nil || ds.Mode != model.ModeNS {
			continue
		}
		ds.Records = append(ds.Records, r)
		if !r.Proxied {
			continue
		}
		h := r.FQDN(ds.Name)
		rt := s.hosts[h]
		if rt == nil {
			rt = &Route{Host: h, Domain: ds}
			s.hosts[h] = rt
		}
		// All proxied addresses of one name are its origins, on the port the
		// domain's first origin uses.
		rt.Origins = append(rt.Origins, model.Origin{Addr: r.Content, Port: ds.Origins[0].Port})
	}

	for _, r := range s.hosts {
		s.routes[r.Domain.ID] = append(s.routes[r.Domain.ID], r)
	}
	for _, list := range s.routes {
		slices.SortFunc(list, func(a, b *Route) int {
			if (a.Host == a.Domain.Name) != (b.Host == b.Domain.Name) {
				if a.Host == a.Domain.Name {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Host, b.Host)
		})
	}

	e.geo.SetOverrides(settings.GeoOverrides)
	for id, rt := range e.rts {
		cur, prev := s.byID[id], rt.cur.Load()
		if cur != nil && prev != nil {
			rt.refresh(e.now()) // finish the period under the old rules
		}
		rt.cur.Store(cur)
		if cur == nil {
			delete(e.rts, id)
			continue
		}
		if prev != nil {
			rt.rebase(e.now(), prev)
		}
		rt.refresh(e.now())
	}
	e.snap.Store(s)
	for _, fn := range e.hooks {
		fn(s)
	}
	return nil
}

func set(v []string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, s := range v {
		m[s] = true
	}
	return m
}

// Domain returns a domain by ID, or nil.
func (s *Snapshot) Domain(id int64) *DomainState { return s.byID[id] }

// Route returns the route of a normalized hostname, or nil. Only hostnames an
// admin added have one: anything else must be refused, or the server would be
// an open proxy.
func (s *Snapshot) Route(host string) *Route { return s.hosts[host] }

// SlugRoute returns the route behind <slug>.<edge zone>, or nil.
func (s *Snapshot) SlugRoute(slug string) *Route { return s.slugs[slug] }

// Zone returns the ModeNS domain that contains name, or nil.
func (s *Snapshot) Zone(name string) *DomainState {
	for {
		if z := s.zones[name]; z != nil {
			return z
		}
		_, rest, ok := strings.Cut(name, ".")
		if !ok {
			return nil
		}
		name = rest
	}
}

// Routes returns every served hostname of a domain, the domain's name first.
// The slice is shared: do not modify it.
func (s *Snapshot) Routes(domainID int64) []*Route { return s.routes[domainID] }

// Origins returns the origins of a route in the order they should be tried:
// healthy primaries (rotated for load balancing), healthy backups, then the
// ones that look down, which beats failing without trying.
func (e *Engine) Origins(r *Route) []model.Origin {
	n := int(e.rr.Add(1) % uint64(max(len(r.Origins), 1)))
	rank := func(o model.Origin) int {
		k := 0
		if o.Backup {
			k = 1
		}
		if !e.Health.Up(o.Addr, r.Domain.OriginPort(o)) {
			k += 2
		}
		return k
	}
	out := append(slices.Clone(r.Origins[n:]), r.Origins[:n]...)
	slices.SortStableFunc(out, func(a, b model.Origin) int { return rank(a) - rank(b) })
	return out
}

// OriginPort resolves the default port of an origin.
func (d *DomainState) OriginPort(o model.Origin) int {
	switch {
	case o.Port != 0:
		return o.Port
	case d.OriginScheme == "https":
		return 443
	}
	return 80
}

// DirectAddrs returns the addresses to hand to visitors who bypass the edge:
// those of the best-ranked group of origins. It is empty when the origins are
// hostnames that have not been resolved yet.
func (e *Engine) DirectAddrs(r *Route) []netip.Addr {
	groups := [4][]netip.Addr{}
	for _, o := range r.Origins {
		port := r.Domain.OriginPort(o)
		g := 0
		if o.Backup {
			g = 1
		}
		if !e.Health.Up(o.Addr, port) {
			g += 2
		}
		groups[g] = append(groups[g], e.Health.Addrs(o.Addr, port)...)
	}
	for _, g := range groups {
		if len(g) > 0 {
			return g
		}
	}
	return nil
}
