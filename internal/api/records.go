package api

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

func (s *server) listRecords(c *call) error {
	snap, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	// From the store: outside ns mode the engine does not load them.
	records, err := s.Engine.Store.Records(c.ctx(), ds.ID)
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]any{"records": records, "managed": s.managedRecords(snap, ds)})
}

// managedRecords shows, as records, where the domain's own hostnames lead
// visitors who do not go through the edge.
func (s *server) managedRecords(snap *engine.Snapshot, ds *engine.DomainState) []model.Record {
	out := []model.Record{}
	if ds.Mode != model.ModeNS {
		return out
	}
	for _, h := range ds.Hosts() {
		name := "@"
		if h != ds.Name {
			name = strings.TrimSuffix(h, "."+ds.Name)
		}
		for _, a := range s.Engine.DirectAddrs(snap.Route(h)) {
			typ := "AAAA"
			if a.Is4() {
				typ = "A"
			}
			out = append(out, model.Record{DomainID: ds.ID, Name: name, Type: typ, Content: a.String(),
				TTL: snap.Settings.DNSTTL, Proxied: true})
		}
	}
	return out
}

func (s *server) createRecord(c *call) error {
	return s.saveRecord(c, 0, "record.create", http.StatusCreated)
}

func (s *server) updateRecord(c *call) error {
	rid, err := c.id("rid")
	if err != nil {
		return err
	}
	return s.saveRecord(c, rid, "record.update", http.StatusOK)
}

func (s *server) saveRecord(c *call, rid int64, action string, status int) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	var r model.Record
	if err := c.decode(&r); err != nil {
		return err
	}
	r.ID = rid
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		set, err := s.Engine.Store.Settings(ctx)
		if err != nil {
			return entry{}, err
		}
		if err := r.Normalize(&d, &set); err != nil {
			return entry{}, err
		}
		if r.Proxied && reserved(r.FQDN(d.Name), &set) {
			return entry{}, invalid("name", "reserved_host")
		}
		return entry{action, d.Name, r.Name + " " + r.Type}, s.Engine.Store.SaveRecord(ctx, &d, &r)
	})
	if err != nil {
		return err
	}
	return c.json(status, r)
}

func (s *server) deleteRecord(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	rid, err := c.id("rid")
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		records, err := s.Engine.Store.Records(ctx, id)
		if err != nil {
			return entry{}, err
		}
		i := slices.IndexFunc(records, func(r model.Record) bool { return r.ID == rid })
		if i < 0 {
			return entry{}, store.ErrNotFound
		}
		return entry{"record.delete", d.Name, records[i].Name + " " + records[i].Type}, s.Engine.Store.DeleteRecord(ctx, &d, rid)
	})
	if err != nil {
		return err
	}
	return c.noContent()
}
