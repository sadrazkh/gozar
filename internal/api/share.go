package api

import (
	"crypto/subtle"
	"net/http"
	"sync"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

const (
	sharePerMinute = 60     // per client; a page that is left open asks now and then
	maxWindow      = 50_000 // clients counted at once
)

// window counts requests per client in fixed windows of a minute.
type window struct {
	mu  sync.Mutex
	end time.Time
	n   map[string]int
}

// allow returns 0, or how long to wait when the client has had its share.
func (l *window) allow(client string, limit int, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.end) || len(l.n) >= maxWindow {
		clear(l.n)
		l.end = now.Add(time.Minute)
	}
	if l.n[client] >= limit {
		return l.end.Sub(now)
	}
	l.n[client]++
	return 0
}

type shareQuota struct {
	Bytes  int64  `json:"bytes"`
	Period string `json:"period"`
}

// shareView is what a customer sees about their own domain. Nothing in it may
// tell where the origin is.
type shareView struct {
	BrandName   string            `json:"brand_name"`
	SupportText string            `json:"support_text"`
	DefaultLang string            `json:"default_lang"`
	Domain      string            `json:"domain"`
	State       string            `json:"state"`
	Usage       usageView         `json:"usage"`
	Quota       shareQuota        `json:"quota"`
	ExpiresAt   int64             `json:"expires_at"`
	Series      []model.HourPoint `json:"series"`
}

func (s *server) publicShare(c *call) error {
	if wait := s.shares.allow(clientKey(c.r), sharePerMinute, s.now()); wait > 0 {
		return tooMany(wait)
	}
	snap := s.Engine.Snapshot()
	ds := findShared(snap, c.r.PathValue("token"))
	if ds == nil {
		return store.ErrNotFound
	}
	set := &snap.Settings
	sp, _ := newSpan("30d", s.now(), set.Location())
	series, _, _, err := s.traffic(c.ctx(), ds.ID, sp)
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, shareView{BrandName: set.BrandName, SupportText: set.SupportText,
		DefaultLang: set.DefaultLang, Domain: ds.Name, State: ds.State(s.now()), Usage: usageOf(ds),
		Quota: shareQuota{Bytes: ds.Quota.Bytes, Period: ds.Quota.Period}, ExpiresAt: ds.ExpiresAt, Series: series})
}

func findShared(snap *engine.Snapshot, token string) (found *engine.DomainState) {
	for _, ds := range snap.Domains {
		if ds.ShareToken != "" && subtle.ConstantTimeCompare([]byte(ds.ShareToken), []byte(token)) == 1 {
			found = ds
		}
	}
	return found
}
