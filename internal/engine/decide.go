package engine

import (
	"net/http"
	"net/netip"
	"time"

	"gozar/internal/model"
)

// Reasons a decision was made. They are shown in the panel and in logs.
const (
	ReasonGeo      = "geo"      // the geo policy matched the visitor's country
	ReasonQuota    = "quota"    // the quota is used up
	ReasonExpired  = "expired"  // the subscription has ended
	ReasonDisabled = "disabled" // switched off by the admin
	ReasonACME     = "acme"     // a certificate is being issued
	ReasonBlocked  = "blocked"  // blocked address or country
	ReasonDefault  = "default"  // nothing special applied
)

// Grace is how long the edge keeps serving visitors after our DNS has started
// sending them to the origin: resolvers and browsers still hold the old answer.
const Grace = 10 * time.Minute

// DNSDecision says which address a visitor gets.
type DNSDecision struct {
	Edge    bool // false = the origin's own address
	Reason  string
	Country string
}

// Actions of an HTTPDecision.
const (
	ActProxy    = "proxy"
	ActRedirect = "redirect" // 307 to Domain.DirectHost, keeping path and query
	ActBlock    = "block"    // Status with an error page
)

// HTTPDecision says what the edge does with a request.
type HTTPDecision struct {
	Action  string
	Status  int // ActBlock only
	Reason  string
	Country string
}

// over reports whether the domain has used up what was paid for.
func (d *DomainState) over(now time.Time) (reason string, since time.Time) {
	if d.ExpiresAt != 0 && now.Unix() >= d.ExpiresAt {
		return ReasonExpired, time.Unix(d.ExpiresAt, 0)
	}
	if d.quotaUsed() {
		return ReasonQuota, time.Unix(d.overSince.Load(), 0)
	}
	return "", time.Time{}
}

func (d *DomainState) quotaUsed() bool {
	return d.Quota.Bytes > 0 && d.Used() >= d.Quota.Bytes
}

// wantsEdge applies the geo policy.
func (d *DomainState) wantsEdge(country string) (edge bool, reason string) {
	if d.Geo.Mode == model.GeoOff {
		return true, ReasonDefault
	}
	if country == "" {
		return d.Geo.Unknown == model.UnknownEdge, ReasonGeo
	}
	return d.geoCountries[country] == (d.Geo.Mode == model.GeoOnly), ReasonGeo
}

// DecideDNS chooses the address for a visitor. ip is the client subnet from
// EDNS when the resolver sent one, else the resolver's own address.
func (e *Engine) DecideDNS(d *DomainState, ip netip.Addr) DNSDecision {
	now := e.now()
	country := e.Country(ip)
	out := func(edge bool, reason string) DNSDecision {
		return DNSDecision{Edge: edge, Reason: reason, Country: country}
	}
	if !d.Enabled {
		return out(false, ReasonDisabled)
	}
	// Certificate authorities check from abroad. While one is checking,
	// everybody has to reach the edge, or it would ask the origin instead.
	if d.acmePending(now) {
		return out(true, ReasonACME)
	}
	if reason, _ := d.over(now); reason != "" {
		switch d.Quota.Action {
		case model.OverDirect:
			return out(false, reason)
		case model.OverBlock:
			return out(true, reason) // the edge explains it
		}
	}
	return out(d.wantsEdge(country))
}

// DecideHTTP chooses what to do with a request that reached the edge.
func (e *Engine) DecideHTTP(d *DomainState, ip netip.Addr) HTTPDecision {
	now := e.now()
	ip = ip.Unmap()
	country := e.Country(ip)
	out := func(action, reason string, status int) HTTPDecision {
		return HTTPDecision{Action: action, Status: status, Reason: reason, Country: country}
	}
	leave := func(reason string, since time.Time) HTTPDecision {
		switch {
		case d.Mode != model.ModeProxy && now.Sub(since) < Grace:
			return out(ActProxy, reason, 0)
		case d.DirectHost != "":
			return out(ActRedirect, reason, 0)
		}
		return out(ActBlock, reason, http.StatusServiceUnavailable)
	}

	if d.blockedCountry[country] {
		return out(ActBlock, ReasonBlocked, http.StatusForbidden)
	}
	for _, p := range d.blockedCIDRs {
		if p.Contains(ip) {
			return out(ActBlock, ReasonBlocked, http.StatusForbidden)
		}
	}
	if !d.Enabled {
		return leave(ReasonDisabled, time.Unix(d.UpdatedAt, 0))
	}
	if reason, since := d.over(now); reason != "" {
		switch d.Quota.Action {
		case model.OverDirect:
			return leave(reason, since)
		case model.OverBlock:
			return out(ActBlock, reason, http.StatusServiceUnavailable)
		}
		// OverThrottle: keep going, SpeedKbps slows it down.
	}
	if edge, reason := d.wantsEdge(country); !edge {
		switch d.Geo.EdgeAction {
		case model.EdgeActionRedirect:
			return out(ActRedirect, reason, 0)
		case model.EdgeActionBlock:
			return out(ActBlock, reason, http.StatusForbidden)
		}
		return out(ActProxy, reason, 0)
	}
	return out(ActProxy, ReasonDefault, 0)
}

// State summarises the domain for the panel: active, disabled, expired,
// over_quota or throttled.
func (d *DomainState) State(now time.Time) string {
	if !d.Enabled {
		return "disabled"
	}
	reason, _ := d.over(now)
	switch {
	case reason == "":
		return "active"
	case d.Quota.Action == model.OverThrottle:
		return "throttled"
	case reason == ReasonExpired:
		return "expired"
	}
	return "over_quota"
}

// MustStop reports whether transfers already in flight have to end. The edge
// asks before every chunk, so one long download or WebSocket cannot run far
// past the quota. It follows the current configuration, not the one the
// request started with.
func (r *Runtime) MustStop() bool {
	d := r.cur.Load()
	if d == nil {
		return true // deleted
	}
	now := r.e.now()
	grace := Grace
	if d.Mode == model.ModeProxy {
		grace = 0 // our DNS sends nobody here, so there are no latecomers
	}
	if !d.Enabled {
		return now.Sub(time.Unix(d.UpdatedAt, 0)) >= grace
	}
	reason, since := d.over(now)
	if reason == "" {
		return false
	}
	switch d.Quota.Action {
	case model.OverBlock:
		return true
	case model.OverDirect:
		return now.Sub(since) >= grace
	}
	return false
}

// SpeedKbps returns the domain's speed limit right now in kilobits per second,
// 0 for none.
func (r *Runtime) SpeedKbps() int64 {
	d := r.cur.Load()
	if d == nil {
		return 0
	}
	limit := d.Limits.BandwidthKbps
	if d.Quota.Action == model.OverThrottle {
		if reason, _ := d.over(r.e.now()); reason != "" && (limit == 0 || d.Quota.ThrottleKbps < limit) {
			limit = d.Quota.ThrottleKbps
		}
	}
	return limit
}
