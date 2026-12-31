package edge

import (
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"gozar/internal/cache"
	"gozar/internal/engine"
	"gozar/internal/model"
)

// Reasons the edge adds to those of the engine, for the request log.
const (
	reasonHTTPS         = "https"      // sent from HTTP to HTTPS
	reasonRateLimit     = "rate_limit" // Limits.RPSPerIP
	reasonMaxConns      = "max_conns"  // Limits.MaxConns
	reasonLoop          = "loop"       // the origin leads back to this server
	reasonOriginDown    = "origin_down"
	reasonOriginTimeout = "origin_timeout"
)

// statusClientGone is logged when a visitor leaves before getting an answer.
const statusClientGone = 499

const (
	maxLoggedPath = 256
	acmePrefix    = "/.well-known/acme-challenge/"
	maxDrain      = 256 << 10 // what net/http itself reads of an unwanted body
)

// visit is one request for a customer's domain.
type visit struct {
	s       *Server
	r       *http.Request // as received; its Body must only be read through proxy
	m       *meter
	set     *model.Settings
	route   *engine.Route
	d       *engine.DomainState
	ip      netip.Addr
	start   time.Time
	country string
	action  string
	reason  string
	cache   string
	fill    *cache.Fill    // nil unless the response may be stored
	upload  *upload        // nil without a request body
	res     *http.Response // the origin's, once there is one
}

// handle is the entry point of both listeners.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.active.Add(1)
	defer s.active.Add(-1)

	// net/http itself reads what is left of a body and flushes what is left of
	// a response. Neither may depend on the visitor's goodwill.
	rc := http.NewResponseController(w)
	if r.ContentLength != 0 {
		rc.SetReadDeadline(time.Now().Add(s.timeouts.stall))
	}
	defer func() { rc.SetWriteDeadline(time.Now().Add(s.timeouts.stall)) }()

	snap := s.engine.Snapshot()
	host := hostname(r.Host)
	route := snap.Route(host)
	isPanel := s.panel != nil && host != "" && host == snap.Settings.PanelHost
	switch {
	case (route == nil && !isPanel) || !wellFormed(r) || (r.TLS != nil && !sameOwner(snap, host, r.TLS.ServerName)):
		// Anything else would make this an open proxy, or let a visitor reach
		// one domain under the name of another.
		writePage(w, r, &snap.Settings, "", http.StatusMisdirectedRequest, pageUnknownHost)
	case isPanel && r.TLS == nil:
		redirect(w, http.StatusPermanentRedirect, "https://"+host+r.URL.RequestURI())
	case isPanel:
		in := r.WithContext(r.Context())
		if r.ContentLength != 0 {
			b := &body{src: r.Body, rc: rc, stall: s.timeouts.stall}
			defer b.Close()
			in.Body = b
		}
		s.panel.ServeHTTP(w, in)
	default:
		s.visit(w, r, rc, snap, route)
	}
}

// hostname normalizes a Host header.
func hostname(h string) string {
	if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	return model.NormalizeHost(h)
}

// wellFormed refuses tunnels and request targets that are not a path.
func wellFormed(r *http.Request) bool {
	return r.Method != http.MethodConnect && r.URL.Opaque == "" && (r.URL.Path == "" || r.URL.Path[0] == '/')
}

// sameOwner reports whether a TLS connection made for sni may ask for host.
// Browsers do reuse a connection for other names on the same certificate.
func sameOwner(snap *engine.Snapshot, host, sni string) bool {
	if sni = model.NormalizeHost(sni); sni == host {
		return true
	}
	a, b := snap.Route(sni), snap.Route(host)
	return a != nil && b != nil && a.Domain == b.Domain
}

func (s *Server) visit(w http.ResponseWriter, r *http.Request, rc *http.ResponseController, snap *engine.Snapshot, route *engine.Route) {
	d := route.Domain
	ip := addrOf(r.RemoteAddr)
	dec := s.engine.DecideHTTP(d, ip)
	limits := s.limitsOf(d.ID)
	v := &visit{s: s, r: r, set: &snap.Settings, route: route, d: d, ip: ip, start: time.Now(),
		country: dec.Country, action: dec.Action, reason: dec.Reason,
		m: &meter{ResponseWriter: w, rc: rc, ctx: r.Context(), rt: d.Runtime, speed: &limits.speed, country: dec.Country,
			head: r.Method == http.MethodHead, stall: s.timeouts.stall, idle: s.timeouts.idle},
	}
	v.m.count(headerSize(r.Header)+len(r.Method)+len(r.RequestURI)+len(r.Host)+len("  HTTP/1.1\r\nHost: \r\n\r\n"), 0)
	defer v.done()

	switch {
	case slices.Contains(r.Header["Cdn-Loop"], s.id):
		v.refuse(http.StatusLoopDetected, reasonLoop)
	case r.TLS == nil && d.ForceHTTPS && d.TLSMode != model.TLSOff && !strings.HasPrefix(r.URL.Path, acmePrefix) && s.secure(route.Host):
		v.redirect(http.StatusPermanentRedirect, "https://"+route.Host, reasonHTTPS)
	case dec.Action == engine.ActRedirect:
		v.redirect(http.StatusTemporaryRedirect, scheme(r)+"://"+d.DirectHost, dec.Reason)
	case dec.Action == engine.ActBlock:
		v.refuse(dec.Status, dec.Reason)
	case d.Limits.RPSPerIP > 0 && !limits.rate.allow(clientKey(ip), d.Limits.RPSPerIP, v.start):
		w.Header().Set("Retry-After", "1")
		v.refuse(http.StatusTooManyRequests, reasonRateLimit)
	case !d.Runtime.Open():
		w.Header().Set("Retry-After", "5")
		v.refuse(http.StatusServiceUnavailable, reasonMaxConns)
	default:
		defer d.Runtime.Close()
		if d.State(s.engine.Now()) == "throttled" {
			v.action, v.reason = "throttle", v.overReason()
		}
		v.serve()
	}
}

func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// serve answers from the cache or the origin.
func (v *visit) serve() {
	if v.s.cache == nil || !v.d.Cache.Enabled {
		v.proxy()
		return
	}
	site := cache.Site{Domain: v.d.ID, Scheme: scheme(v.r), Host: v.route.Host, TTL: time.Duration(v.d.Cache.TTL) * time.Second}
	hit, fill := v.s.cache.Lookup(site, v.r)
	switch {
	case hit != nil:
		v.cache = "HIT"
		v.m.Header().Set("X-Cache", "HIT")
		if err := hit.Serve(v.m, v.r); err != nil || v.m.failed {
			panic(http.ErrAbortHandler) // the visitor must not take it for complete
		}
		return
	case fill != nil:
		defer fill.Close()
		v.fill = fill
	}
	v.cache = "BYPASS" // until the response turns out to be cacheable
	v.proxy()
}

// done logs the request, whichever way it ended.
func (v *visit) done() {
	if v.m.cut.Load() {
		v.reason = v.overReason()
	}
	if v.m.status == 0 {
		v.m.status = statusClientGone
	}
	v.d.Runtime.Done(model.RequestLog{
		At: v.start.UnixMilli(), Host: v.route.Host, Method: truncate(v.r.Method, 16), Path: truncate(v.r.URL.Path, maxLoggedPath),
		Status: v.m.status, Bytes: v.m.out.Load(), Duration: time.Since(v.start).Milliseconds(),
		IP: v.ip.String(), Country: v.country, Cache: v.cache, Action: v.action, Reason: v.reason,
	})
}

// overReason says why the domain is throttled or was cut off.
func (v *visit) overReason() string {
	switch d := v.s.engine.Snapshot().Domain(v.d.ID); {
	case d == nil || !d.Enabled:
		return engine.ReasonDisabled
	case d.ExpiresAt != 0 && v.s.engine.Now().Unix() >= d.ExpiresAt:
		return engine.ReasonExpired
	}
	return engine.ReasonQuota
}

func truncate(s string, n int) string {
	if len(s) > n {
		s = s[:n] + "…"
	}
	return strings.ToValidUTF8(s, "?")
}

func (v *visit) redirect(status int, base, reason string) {
	v.action, v.reason = engine.ActRedirect, reason
	v.m.free = true
	v.drain()
	redirect(v.m, status, base+v.r.URL.RequestURI())
}

// redirect sends no body: every byte costs the domain's owner.
func redirect(w http.ResponseWriter, status int, to string) {
	h := w.Header()
	h.Set("Location", to)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", "0")
	w.WriteHeader(status)
}

// refuse answers with an error page because of a policy.
func (v *visit) refuse(status int, reason string) {
	v.action = engine.ActBlock
	v.fail(status, reason)
}

// fail answers with an error page.
func (v *visit) fail(status int, reason string) {
	v.reason = reason
	v.m.free = true
	v.drain()
	kind := pageUnavailable
	switch reason {
	case engine.ReasonBlocked:
		kind = pageBlocked
	case engine.ReasonGeo:
		kind = pageRegion
	case reasonRateLimit:
		kind = pageRateLimit
	case reasonMaxConns:
		kind = pageBusy
	case reasonLoop:
		kind = pageLoop
	case reasonOriginDown, reasonOriginTimeout:
		kind = pageOrigin
	}
	writePage(v.m, v.r, v.set, v.route.Host, status, kind)
}

// drain takes in the body of a request that is answered without it. net/http
// would do that too, for the sake of the connection, but nobody would count it.
// Who announces more than maxDrain is answered at once.
func (v *visit) drain() {
	if v.r.ContentLength == 0 {
		return
	}
	if v.upload != nil {
		v.upload.Close() // the transport may still be at it
	}
	if v.r.ContentLength < maxDrain && v.r.Header.Get("Expect") == "" {
		buf := buffers.Get()
		defer buffers.Put(buf)
		for left := maxDrain; left > 0; {
			n, err := v.r.Body.Read(buf[:min(len(buf), left)])
			v.m.count(n, 0)
			left -= n
			if err == io.EOF {
				return
			}
			if err != nil {
				break
			}
		}
	}
	if v.r.ProtoMajor == 1 {
		// Makes net/http give up on the rest, and close the connection after
		// the answer.
		v.m.rc.SetReadDeadline(time.Now().Add(-time.Second))
	}
}

// requestPath returns the path and query to ask the origin for, untouched.
func requestPath(in *url.URL) url.URL {
	return url.URL{Path: in.Path, RawPath: in.RawPath, RawQuery: in.RawQuery, ForceQuery: in.ForceQuery}
}
