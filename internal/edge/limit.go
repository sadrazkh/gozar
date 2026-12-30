package edge

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

// limits is the state behind a domain's speed and rate limits. It lives as
// long as the domain, across configuration changes.
type limits struct {
	speed pacer
	rate  buckets
}

// pacer shares a speed limit between all transfers of a domain, first come
// first served. A transfer takes a ticket for its bytes and goes ahead once
// everything before it has been paid for by the passing of time. So a chunk of
// any size gets through, and a changed limit applies to those already waiting.
type pacer struct {
	mu         sync.Mutex
	at         time.Time
	paid, sold float64 // bytes since the beginning
}

const maxPause = 500 * time.Millisecond

// wait blocks until n bytes may pass. kbps is asked again while waiting; 0
// means no limit.
func (p *pacer) wait(ctx context.Context, n int, kbps func() int64) error {
	limit := kbps()
	if limit <= 0 || n <= 0 {
		return nil
	}
	p.mu.Lock()
	p.advance(limit)
	ticket := p.sold
	p.sold += float64(n)
	for {
		ahead := ticket - p.paid
		p.mu.Unlock()
		if ahead <= 0 {
			return nil
		}
		pause := time.Duration(ahead / bytesPerSecond(limit) * float64(time.Second))
		select {
		case <-ctx.Done():
			p.mu.Lock()
			p.paid += float64(n) // nobody has to wait for these bytes any more
			p.mu.Unlock()
			return ctx.Err()
		case <-time.After(min(max(pause, time.Millisecond), maxPause)):
		}
		if limit = kbps(); limit <= 0 {
			return nil
		}
		p.mu.Lock()
		p.advance(limit)
	}
}

// advance pays for the time since the last call. An idle domain saves up a
// quarter of a second.
func (p *pacer) advance(limit int64) {
	now := time.Now()
	bps := bytesPerSecond(limit)
	p.paid = min(p.paid+now.Sub(p.at).Seconds()*bps, p.sold+bps/4)
	p.at = now
}

func bytesPerSecond(kbps int64) float64 { return float64(kbps) * 1000 / 8 }

const maxChunk = 32 << 10

// chunk returns how much to move at a time: about an eighth of a second's
// worth, so that a slow transfer flows evenly.
func chunk(kbps int64) int {
	if kbps <= 0 {
		return maxChunk
	}
	return int(min(max(bytesPerSecond(kbps)/8, 1<<10), maxChunk))
}

// buckets limits the request rate of every client of a domain. A client may
// spend one second's worth at once.
type buckets struct {
	mu    sync.Mutex
	m     map[netip.Addr]bucket
	swept time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

const maxBuckets = 1 << 16

func (b *buckets) allow(who netip.Addr, perSecond int, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[netip.Addr]bucket{}
	}
	b.sweep(now)
	limit := float64(perSecond)
	v, known := b.m[who]
	if known {
		v.tokens = min(v.tokens+now.Sub(v.at).Seconds()*limit, limit)
	} else {
		v.tokens = limit
		if len(b.m) >= maxBuckets {
			for other := range b.m { // any one will do
				delete(b.m, other)
				break
			}
		}
	}
	v.at = now
	ok := v.tokens >= 1
	if ok {
		v.tokens--
	}
	b.m[who] = v
	return ok
}

// sweep now and then forgets the clients whose bucket is full again, which
// takes a second at most.
func (b *buckets) sweep(now time.Time) {
	since := now.Sub(b.swept)
	if since < time.Second || (since < time.Minute && len(b.m) < maxBuckets) {
		return
	}
	b.swept = now
	for who, v := range b.m {
		if now.Sub(v.at) >= time.Second {
			delete(b.m, who)
		}
	}
}
