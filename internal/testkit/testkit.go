// Package testkit builds a real engine on a throwaway database for tests.
package testkit

import (
	"context"
	"log/slog"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

// Geo is a country lookup with fixed answers.
type Geo struct {
	mu sync.RWMutex
	m  map[string]string
}

// Set pins an address to a country.
func (g *Geo) Set(ip, country string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m[ip] = country
}

// Country implements engine.Locator.
func (g *Geo) Country(a netip.Addr) string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.m[a.Unmap().String()]
}

// SetOverrides implements engine.Locator.
func (g *Geo) SetOverrides([]model.GeoOverride) {}

// Kit is an engine with helpers that fail the test on error.
type Kit struct {
	*engine.Engine
	Geo *Geo
	T   testing.TB
}

// New starts from: edge 198.51.100.1 / 2001:db8::1, edge zone cdn.test.net,
// private origins allowed (tests run them on 127.0.0.1), 5.160.0.1 in IR and
// 88.198.0.1 in DE. edit may change the settings.
func New(t testing.TB, edit func(*model.Settings)) *Kit {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gozar.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := model.DefaultSettings()
	s.EdgeIPv4, s.EdgeIPv6, s.EdgeZone, s.AllowPrivateOrigins = "198.51.100.1", "2001:db8::1", "cdn.test.net", true
	if edit != nil {
		edit(&s)
	}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSettings(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	geo := &Geo{m: map[string]string{"5.160.0.1": "IR", "88.198.0.1": "DE"}}
	e, err := engine.New(context.Background(), st, geo, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return &Kit{Engine: e, Geo: geo, T: t}
}

// Add creates a domain, by default example.com in proxy mode with the origin
// 9.9.9.9, and reloads the engine.
func (k *Kit) Add(edit func(*model.Domain)) *engine.DomainState {
	k.T.Helper()
	d := model.Domain{Name: "example.com", Mode: model.ModeProxy, Enabled: true, Origins: []model.Origin{{Addr: "9.9.9.9"}}}
	if edit != nil {
		edit(&d)
	}
	if d.Slug == "" {
		d.Slug = "s" + d.Name[:min(len(d.Name), 5)]
	}
	s := k.Snapshot().Settings
	if err := d.Normalize(&s); err != nil {
		k.T.Fatal(err)
	}
	if err := k.Store.CreateDomain(context.Background(), &d); err != nil {
		k.T.Fatal(err)
	}
	k.reload()
	return k.Snapshot().Domain(d.ID)
}

// Update changes a stored domain and reloads the engine.
func (k *Kit) Update(id int64, edit func(*model.Domain)) *engine.DomainState {
	k.T.Helper()
	d, err := k.Store.Domain(context.Background(), id)
	if err != nil {
		k.T.Fatal(err)
	}
	edit(&d)
	s := k.Snapshot().Settings
	if err := d.Normalize(&s); err != nil {
		k.T.Fatal(err)
	}
	if err := k.Store.UpdateDomain(context.Background(), &d); err != nil {
		k.T.Fatal(err)
	}
	k.reload()
	return k.Snapshot().Domain(id)
}

// Record adds a DNS record to a domain and reloads the engine.
func (k *Kit) Record(d *engine.DomainState, r model.Record) model.Record {
	k.T.Helper()
	s := k.Snapshot().Settings
	if err := r.Normalize(&d.Domain, &s); err != nil {
		k.T.Fatal(err)
	}
	if err := k.Store.SaveRecord(context.Background(), &d.Domain, &r); err != nil {
		k.T.Fatal(err)
	}
	k.reload()
	return r
}

func (k *Kit) reload() {
	k.T.Helper()
	if err := k.Reload(context.Background()); err != nil {
		k.T.Fatal(err)
	}
}
