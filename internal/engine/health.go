package engine

import (
	"net"
	"net/netip"
	"strconv"
	"sync"

	"gozar/internal/model"
)

// Health remembers the last check of every origin. The checker writes it, the
// DNS server and the edge read it.
type Health struct {
	mu sync.RWMutex
	m  map[string]model.OriginHealth
}

func newHealth() *Health { return &Health{m: map[string]model.OriginHealth{}} }

func healthKey(addr string, port int) string { return net.JoinHostPort(addr, strconv.Itoa(port)) }

// Set stores a check result under its Addr and Port.
func (h *Health) Set(v model.OriginHealth) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.m[healthKey(v.Addr, v.Port)] = v
}

// Get returns the last check of an origin.
func (h *Health) Get(addr string, port int) (model.OriginHealth, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	v, ok := h.m[healthKey(addr, port)]
	return v, ok
}

// Keep forgets every origin that is not in the given set of addr:port keys.
func (h *Health) Keep(keys map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k := range h.m {
		if !keys[k] {
			delete(h.m, k)
		}
	}
}

// Up reports whether an origin is usable. Unchecked origins count as up.
func (h *Health) Up(addr string, port int) bool {
	v, ok := h.Get(addr, port)
	return !ok || v.Up
}

// Addrs returns the addresses of an origin: itself, or what its hostname last
// resolved to.
func (h *Health) Addrs(addr string, port int) []netip.Addr {
	if a, err := netip.ParseAddr(addr); err == nil {
		return []netip.Addr{a}
	}
	v, _ := h.Get(addr, port)
	out := make([]netip.Addr, 0, len(v.IPs))
	for _, s := range v.IPs {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, a)
		}
	}
	return out
}
