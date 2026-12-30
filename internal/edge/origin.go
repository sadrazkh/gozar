package edge

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
)

const (
	dialTimeout = 5 * time.Second
	// avoidFor is how long an origin that refused a connection is tried last.
	// The health checker takes a while to notice, and until then every visitor
	// would wait for the dial to time out.
	avoidFor = 10 * time.Second
)

var errForbiddenOrigin = errors.New("origin address not allowed")

// origins pools connections to the customers' servers.
type origins struct {
	mu     sync.Mutex
	pools  map[poolKey]*http.Transport
	failed map[string]time.Time // host:port -> avoid until
}

// poolKey is everything a connection depends on besides its address. When any
// of it changes, requests move to a new pool.
type poolKey struct {
	domain       int64
	https        bool
	sni          string // https only
	verify       bool   // https only
	allowPrivate bool
	edge4, edge6 string
}

func newOrigins() *origins {
	return &origins{pools: map[poolKey]*http.Transport{}, failed: map[string]time.Time{}}
}

// keyFor returns the pool of a domain for requests that send the given Host.
func keyFor(d *engine.DomainState, s *model.Settings, host string) poolKey {
	k := poolKey{domain: d.ID, allowPrivate: s.AllowPrivateOrigins, edge4: s.EdgeIPv4, edge6: s.EdgeIPv6}
	if d.OriginScheme == "https" {
		k.https, k.sni, k.verify = true, host, d.OriginTLSVerify
	}
	return k
}

// originHost returns the Host header, and TLS name, sent for a route.
func originHost(r *engine.Route) string {
	if r.Domain.OriginHost != "" {
		return r.Domain.OriginHost
	}
	return r.Host
}

func (o *origins) pool(k poolKey) *http.Transport {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.pools[k]
	if t == nil {
		t = newTransport(k)
		o.pools[k] = t
	}
	return t
}

func newTransport(k poolKey) *http.Transport {
	dialer := &net.Dialer{Timeout: dialTimeout, Control: k.guard}
	return &http.Transport{
		DialContext: dialer.DialContext,
		TLSClientConfig: &tls.Config{
			ServerName:         k.sni,
			InsecureSkipVerify: !k.verify, // the admin's choice: many origins have self-signed certificates
		},
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: time.Minute,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       time.Minute,
		MaxIdleConnsPerHost:   32,
		ForceAttemptHTTP2:     true,
		HTTP2:                 &http.HTTP2Config{SendPingTimeout: 30 * time.Second},
		DisableCompression:    true, // the visitor's Accept-Encoding decides
	}
}

// guard checks the address a connection is really about to be made to, after
// name resolution, so an origin's hostname cannot lead into the server's own
// network or back to the edge.
func (k poolKey) guard(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	edge := model.Settings{EdgeIPv4: k.edge4, EdgeIPv6: k.edge6}
	if edge.IsEdge(ap.Addr()) || (!k.allowPrivate && !model.PublicAddr(ap.Addr())) {
		return fmt.Errorf("%w: %s", errForbiddenOrigin, ap.Addr())
	}
	return nil
}

// prune closes the pools the configuration no longer uses. Their busy
// connections finish and then time out.
func (o *origins) prune(snap *engine.Snapshot) {
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, t := range o.pools {
		if !k.current(snap) {
			delete(o.pools, k)
			t.CloseIdleConnections()
		}
	}
	for addr, until := range o.failed {
		if now.After(until) {
			delete(o.failed, addr)
		}
	}
}

func (k poolKey) current(snap *engine.Snapshot) bool {
	d := snap.Domain(k.domain)
	if d == nil || keyFor(d, &snap.Settings, k.sni) != k {
		return false
	}
	switch {
	case !k.https:
		return true
	case d.OriginHost != "":
		return k.sni == d.OriginHost
	}
	r := snap.Route(k.sni)
	return r != nil && r.Domain == d
}

func (o *origins) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, t := range o.pools {
		delete(o.pools, k)
		t.CloseIdleConnections()
	}
}

func (o *origins) avoid(addr string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed[addr] = time.Now().Add(avoidFor)
}

// order moves the addresses that failed a moment ago to the end.
func (o *origins) order(addrs []string) {
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.failed) == 0 {
		return
	}
	rank := map[string]int{}
	for _, a := range addrs {
		if until, ok := o.failed[a]; ok && now.Before(until) {
			rank[a] = 1
		} else if ok {
			delete(o.failed, a)
		}
	}
	slices.SortStableFunc(addrs, func(a, b string) int { return rank[a] - rank[b] })
}
