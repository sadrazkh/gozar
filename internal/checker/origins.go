package checker

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
)

const (
	dialTimeout    = 5 * time.Second
	failuresToDown = 2
	maxOriginIPs   = 16
)

// Codes in OriginHealth.Error, besides nxdomain and timeout.
const (
	errRefused     = "refused"
	errUnreachable = "unreachable"
	errResolve     = "resolve_failed"
	errPrivate     = "private_address"
	errEdge        = "origin_is_edge"
)

// origin identifies one server to check. Domains may share it.
type origin struct {
	addr string
	port int
}

func (o origin) key() string { return net.JoinHostPort(o.addr, strconv.Itoa(o.port)) }

// origins returns the servers behind a domain, including its proxied records.
func origins(snap *engine.Snapshot, d *engine.DomainState) []origin {
	var out []origin
	add := func(list []model.Origin) {
		for _, o := range list {
			if v := (origin{o.Addr, d.OriginPort(o)}); !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
	}
	add(d.Origins)
	if d.Mode == model.ModeNS {
		for _, r := range snap.Routes(d.ID) {
			add(r.Origins)
		}
	}
	return out
}

func (c *Checker) watchOrigins(ctx context.Context) {
	tick := time.NewTicker(c.originEvery)
	defer tick.Stop()
	for {
		c.checkOrigins(ctx, func(origin) bool { return true })
		c.forgetOrigins()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// watchNewOrigins checks origins as soon as they appear: until a hostname is
// resolved our DNS has no address to send its visitors to.
func (c *Checker) watchNewOrigins(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.reloaded:
		}
		c.checkOrigins(ctx, func(o origin) bool {
			_, known := c.e.Health.Get(o.addr, o.port)
			return !known
		})
	}
}

// watched lists the origins of all domains.
func watched(snap *engine.Snapshot) map[string]origin {
	all := map[string]origin{}
	for _, d := range snap.Domains {
		// A disabled domain needs no checks, unless our DNS still answers for
		// it: that sends everybody to the origins, by these results.
		if !d.Enabled && d.Mode == model.ModeProxy {
			continue
		}
		for _, o := range origins(snap, d) {
			all[o.key()] = o
		}
	}
	return all
}

func (c *Checker) checkOrigins(ctx context.Context, wanted func(origin) bool) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, originWorkers)
	for _, o := range watched(c.e.Snapshot()) {
		if !wanted(o) {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			c.checkOrigin(ctx, o)
		})
	}
	wg.Wait()
}

func (c *Checker) forgetOrigins() {
	keep := map[string]bool{}
	for k := range watched(c.e.Snapshot()) {
		keep[k] = true
	}
	c.e.Health.Keep(keep)
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.fails, func(k string, _ int) bool { return !keep[k] })
}

// checkOrigin checks one origin, stores the result and reports whether it
// answered.
func (c *Checker) checkOrigin(ctx context.Context, o origin) bool {
	last, known := c.e.Health.Get(o.addr, o.port)
	h := model.OriginHealth{Addr: o.addr, Port: o.port, IPs: []string{}}
	addrs, code := c.resolve(ctx, o.addr, last.IPs)
	for _, a := range addrs {
		h.IPs = append(h.IPs, a.String())
	}
	h.Error = code
	alive := false
	if len(addrs) > 0 {
		start := time.Now()
		if err := c.dial(ctx, addrs, o.port); err != nil {
			h.Error = cmp.Or(code, dialCode(err))
		} else {
			alive = true
			h.LatencyMS = int(time.Since(start)/time.Millisecond) + 1
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return alive // we were stopped, not the origin
	}

	c.mu.Lock()
	if alive {
		delete(c.fails, o.key())
	} else {
		c.fails[o.key()]++
	}
	h.Up = alive || (c.fails[o.key()] < failuresToDown && (!known || last.Up))
	c.mu.Unlock()
	h.CheckedAt = time.Now().Unix()
	c.e.Health.Set(h)
	if known && last.Up != h.Up {
		c.log.Warn("an origin changed state", "origin", o.key(), "up", h.Up, "error", h.Error)
	}
	return alive
}

// resolve returns the usable addresses of an origin. Our DNS hands them to
// visitors, so neither private ones nor the edge's own may pass. When
// resolving fails, the last known addresses are still the best guess.
func (c *Checker) resolve(ctx context.Context, host string, last []string) (addrs []netip.Addr, code string) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	var found []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		found = []netip.Addr{a}
	} else if found, err = c.lookupIP(ctx, host); err != nil || len(found) == 0 {
		code = errResolve
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			code = errNXDomain
		}
		found = nil
		for _, s := range last {
			if a, err := netip.ParseAddr(s); err == nil {
				found = append(found, a)
			}
		}
	}
	s := &c.e.Snapshot().Settings
	for _, a := range found {
		a = a.Unmap()
		switch {
		case s.IsEdge(a):
			code = errEdge
		case !s.AllowPrivateOrigins && !model.PublicAddr(a):
			code = errPrivate
		case !slices.Contains(addrs, a):
			addrs = append(addrs, a)
		}
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	return addrs[:min(len(addrs), maxOriginIPs)], code
}

// dialAny connects to all addresses at once and is content with one. The error
// is that of the last to fail.
func dialAny(ctx context.Context, addrs []netip.Addr, port int) error {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	errs := make(chan error, len(addrs))
	for _, a := range addrs {
		go func() {
			conn, err := new(net.Dialer).DialContext(ctx, "tcp", netip.AddrPortFrom(a, uint16(port)).String())
			if err == nil {
				conn.Close()
			}
			errs <- err
		}()
	}
	var err error
	for range addrs {
		if err = <-errs; err == nil {
			return nil
		}
	}
	return err
}

func dialCode(err error) string {
	var t net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return errRefused
	case errors.As(err, &t) && t.Timeout():
		return errTimeout
	}
	return errUnreachable
}
