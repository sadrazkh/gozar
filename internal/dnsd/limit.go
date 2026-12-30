package dnsd

import (
	"hash/maphash"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// UDP sources can be forged, so answers may be aimed at a victim. These limits
// cap what one network can be sent. They are generous because a public
// resolver asks once per visitor network, not once per name.
const (
	rrlRate  = 200 // answers per second and network
	rrlBurst = 1000
	rrlSlots = 1 << 16
)

// Verdicts of a rateLimiter.
type verdict int

const (
	pass verdict = iota
	slip         // answer "truncated": real resolvers retry over TCP
	drop
)

// rateLimiter limits answers per source network. Its memory is fixed: networks
// that hash to the same slot share a limit.
type rateLimiter struct {
	seed     maphash.Seed
	now      func() time.Duration // monotonic
	interval time.Duration        // between two answers at the full rate
	burst    time.Duration
	slots    []rrlSlot
}

type rrlSlot struct {
	// paid is how far ahead of the clock the network has used its rate. Being
	// more than the burst ahead is over the limit.
	paid atomic.Int64
	over atomic.Uint32 // answers withheld, to let every second one slip
}

func newRateLimiter(rate, burst int) *rateLimiter {
	start := time.Now()
	interval := time.Second / time.Duration(rate)
	return &rateLimiter{
		seed: maphash.MakeSeed(), now: func() time.Duration { return time.Since(start) },
		interval: interval, burst: time.Duration(burst) * interval, slots: make([]rrlSlot, rrlSlots),
	}
}

func (l *rateLimiter) check(from netip.Addr) verdict {
	slot := &l.slots[maphash.Comparable(l.seed, network(from))%uint64(len(l.slots))]
	now := int64(l.now())
	for {
		old := slot.paid.Load()
		next := max(old, now) + int64(l.interval)
		if next-now > int64(l.burst) {
			if slot.over.Add(1)%2 == 0 {
				return slip
			}
			return drop
		}
		if slot.paid.CompareAndSwap(old, next) {
			return pass
		}
	}
}

// network is what counts as one client: a /24 or an IPv6 /56.
func network(a netip.Addr) netip.Prefix {
	bits := 24
	if a.Is6() {
		bits = 56
	}
	p, _ := a.Prefix(bits) // the zero Prefix for an invalid address
	return p
}

// connLimiter caps open TCP connections in total and per network.
type connLimiter struct {
	total, perNet int

	mu   sync.Mutex
	open int
	nets map[netip.Prefix]int
}

func newConnLimiter(total, perNet int) *connLimiter {
	return &connLimiter{total: total, perNet: perNet, nets: map[netip.Prefix]int{}}
}

func (l *connLimiter) acquire(from netip.Addr) bool {
	n := network(from)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open >= l.total || l.nets[n] >= l.perNet {
		return false
	}
	l.open++
	l.nets[n]++
	return true
}

func (l *connLimiter) release(from netip.Addr) {
	n := network(from)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
	if l.nets[n]--; l.nets[n] == 0 {
		delete(l.nets, n)
	}
}
