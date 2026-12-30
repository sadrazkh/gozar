package api

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
)

// ---- views

type usageView struct {
	PeriodStart int64 `json:"period_start"`
	PeriodEnd   int64 `json:"period_end"` // 0 = never
	BytesIn     int64 `json:"bytes_in"`
	BytesOut    int64 `json:"bytes_out"`
	Used        int64 `json:"used"`
	Percent     int64 `json:"percent"`
}

type instructionRecord struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

type instructions struct {
	Kind    string              `json:"kind"` // a | cname | ns
	Records []instructionRecord `json:"records"`
	Missing string              `json:"missing"` // the setting to fill in first
}

type domainView struct {
	Domain       *model.Domain        `json:"domain"`
	State        string               `json:"state"`
	Usage        usageView            `json:"usage"`
	Live         engine.Rate          `json:"live"`
	Hosts        []string             `json:"hosts"`
	DNS          model.DNSStatus      `json:"dns"`
	Certs        []model.CertStatus   `json:"certs"`
	Origins      []model.OriginHealth `json:"origins"`
	Instructions instructions         `json:"instructions"`
	CertNotAfter int64                `json:"cert_not_after"`
}

// customCertExpiry returns the end date of every uploaded certificate.
func (s *server) customCertExpiry(ctx context.Context) (map[int64]int64, error) {
	certs, err := s.Engine.Store.CustomCerts(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(certs))
	for _, c := range certs {
		out[c.DomainID] = c.NotAfter
	}
	return out, nil
}

func (s *server) view(snap *engine.Snapshot, ds *engine.DomainState, certNotAfter int64) domainView {
	hosts := servedHosts(snap, ds.ID)
	return domainView{
		Domain:       &ds.Domain,
		State:        ds.State(s.now()),
		Usage:        usageOf(ds),
		Live:         ds.Rate(),
		Hosts:        hosts,
		DNS:          s.dnsStatus(ds.ID),
		Certs:        orEmpty(s.Certs.Status(&ds.Domain, hosts)),
		Origins:      s.originHealth(ds),
		Instructions: instruct(&snap.Settings, &ds.Domain),
		CertNotAfter: certNotAfter,
	}
}

func usageOf(ds *engine.DomainState) usageView {
	u := ds.Usage()
	v := usageView{PeriodStart: u.PeriodStart, PeriodEnd: ds.PeriodEnd(), BytesIn: u.BytesIn, BytesOut: u.BytesOut, Used: ds.Used()}
	if ds.Quota.Bytes > 0 {
		v.Percent = int64(float64(v.Used) / float64(ds.Quota.Bytes) * 100)
	}
	return v
}

func servedHosts(snap *engine.Snapshot, domainID int64) []string {
	routes := snap.Routes(domainID)
	hosts := make([]string, len(routes))
	for i, r := range routes {
		hosts[i] = r.Host
	}
	return hosts
}

func (s *server) dnsStatus(domainID int64) model.DNSStatus {
	v := s.Checker.DNSStatus(domainID)
	v.Hosts = append([]model.DNSHost{}, v.Hosts...) // a copy: the original is the checker's
	for i := range v.Hosts {
		v.Hosts[i].Found = orEmpty(v.Hosts[i].Found)
	}
	return v
}

func (s *server) originHealth(ds *engine.DomainState) []model.OriginHealth {
	out := make([]model.OriginHealth, len(ds.Origins))
	for i, o := range ds.Origins {
		port := ds.OriginPort(o)
		h, ok := s.Engine.Health.Get(o.Addr, port)
		if !ok {
			h = model.OriginHealth{Addr: o.Addr, Port: port, Up: true} // it is used until a check fails
		}
		h.IPs = orEmpty(h.IPs)
		out[i] = h
	}
	return out
}

// orEmpty keeps lists from becoming null in JSON.
func orEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// instruct tells what the customer has to enter in their DNS.
func instruct(set *model.Settings, d *model.Domain) instructions {
	in := instructions{Records: []instructionRecord{}}
	add := func(typ, name, value string) {
		if value != "" {
			in.Records = append(in.Records, instructionRecord{Type: typ, Name: name, Value: value})
		}
	}
	if set.EdgeIPv4 == "" {
		in.Missing = "edge_ipv4"
	}
	switch d.Mode {
	case model.ModeNS:
		in.Kind = "ns"
		ns1, ns2 := set.NameServers()
		if ns1 == "" && in.Missing == "" {
			in.Missing = "edge_zone"
		}
		if in.Missing == "" {
			add("NS", d.Name, ns1)
			add("NS", d.Name, ns2)
		}
	case model.ModeCNAME:
		in.Kind = "cname"
		target := set.CNAMETarget(d)
		if target == "" && in.Missing == "" {
			in.Missing = "edge_zone"
		}
		if in.Missing == "" {
			for _, h := range d.Hosts() {
				add("CNAME", h, target)
			}
		}
	default:
		in.Kind = "a"
		if in.Missing == "" {
			for _, h := range d.Hosts() {
				add("A", h, set.EdgeIPv4)
				add("AAAA", h, set.EdgeIPv6)
			}
		}
	}
	return in
}

// ---- reading

// domain returns the domain named in the path as it is served now.
func (s *server) domain(c *call) (*engine.Snapshot, *engine.DomainState, error) {
	id, err := c.id("id")
	if err != nil {
		return nil, nil, err
	}
	snap := s.Engine.Snapshot()
	ds := snap.Domain(id)
	if ds == nil {
		return nil, nil, store.ErrNotFound
	}
	return snap, ds, nil
}

func (s *server) sendDomain(c *call, status int, id int64) error {
	snap := s.Engine.Snapshot()
	ds := snap.Domain(id)
	if ds == nil {
		return store.ErrNotFound
	}
	expiry, err := s.customCertExpiry(c.ctx())
	if err != nil {
		return err
	}
	return c.json(status, s.view(snap, ds, expiry[id]))
}

func (s *server) listDomains(c *call) error {
	expiry, err := s.customCertExpiry(c.ctx())
	if err != nil {
		return err
	}
	snap := s.Engine.Snapshot()
	list := make([]domainView, len(snap.Domains))
	for i, ds := range snap.Domains {
		list[i] = s.view(snap, ds, expiry[ds.ID])
	}
	return c.json(http.StatusOK, map[string]any{"domains": list})
}

func (s *server) getDomain(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}

func (s *server) recentRequests(c *call) error {
	_, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]any{"requests": ds.Recent()})
}

type simulatedDNS struct {
	Edge    bool     `json:"edge"`
	Reason  string   `json:"reason"`
	Answers []string `json:"answers"`
}

type simulatedHTTP struct {
	Action string `json:"action"`
	Status int    `json:"status"`
	Reason string `json:"reason"`
}

type simulation struct {
	IP      string        `json:"ip"`
	Country string        `json:"country"`
	DNS     *simulatedDNS `json:"dns"` // nil: we do not answer for this domain
	HTTP    simulatedHTTP `json:"http"`
}

// simulate shows what would happen to a visitor, without counting anything.
func (s *server) simulate(c *call) error {
	snap, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(c.r.URL.Query().Get("ip")))
	if err != nil || ip.Zone() != "" {
		return errBadJSON
	}
	ip = ip.Unmap()
	h := s.Engine.DecideHTTP(ds, ip)
	out := simulation{IP: ip.String(), Country: h.Country, HTTP: simulatedHTTP{Action: h.Action, Status: h.Status, Reason: h.Reason}}
	if ds.Mode != model.ModeProxy {
		d := s.Engine.DecideDNS(ds, ip)
		out.DNS = &simulatedDNS{Edge: d.Edge, Reason: d.Reason, Answers: []string{}}
		if d.Edge {
			for _, a := range []string{snap.Settings.EdgeIPv4, snap.Settings.EdgeIPv6} {
				if a != "" {
					out.DNS.Answers = append(out.DNS.Answers, a)
				}
			}
		} else {
			for _, a := range s.Engine.DirectAddrs(snap.Route(ds.Name)) {
				out.DNS.Answers = append(out.DNS.Answers, a.String())
			}
		}
	}
	return c.json(http.StatusOK, out)
}

// ---- changing

func (s *server) createDomain(c *call) error {
	var d model.Domain
	if err := c.decode(&d); err != nil {
		return err
	}
	d.ID, d.Slug, d.ShareToken = 0, newSlug(), ""
	err := s.change(c, func(ctx context.Context) (entry, error) {
		set, err := s.Engine.Store.Settings(ctx)
		if err != nil {
			return entry{}, err
		}
		if err := d.Normalize(&set); err != nil {
			return entry{}, err
		}
		return entry{"domain.create", d.Name, string(d.Mode)}, s.Engine.Store.CreateDomain(ctx, &d)
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusCreated, d.ID)
}

// newSlug returns a DNS label that nobody can guess: ten characters, a letter
// first.
func newSlug() string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	const all = letters + "0123456789"
	b := make([]byte, 10)
	for i := range b {
		from := all
		if i == 0 {
			from = letters
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(from)))) // never fails
		b[i] = from[n.Int64()]
	}
	return string(b)
}

func (s *server) updateDomain(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	var d model.Domain
	if err := c.decode(&d); err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		old, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		set, err := s.Engine.Store.Settings(ctx)
		if err != nil {
			return entry{}, err
		}
		d.ID, d.Slug, d.ShareToken, d.CreatedAt, d.UpdatedAt = id, old.Slug, old.ShareToken, old.CreatedAt, old.UpdatedAt
		if err := d.Normalize(&set); err != nil {
			return entry{}, err
		}
		if err := s.recordsFit(ctx, &d, &set); err != nil {
			return entry{}, err
		}
		detail := changed(old, d)
		return entry{"domain.update", d.Name, detail}, s.Engine.Store.UpdateDomain(ctx, &d)
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}

// recordsFit checks the records a domain already has against its new hostnames.
func (s *server) recordsFit(ctx context.Context, d *model.Domain, set *model.Settings) error {
	if d.Mode != model.ModeNS {
		return nil // not in use
	}
	records, err := s.Engine.Store.Records(ctx, d.ID)
	if err != nil {
		return err
	}
	for _, r := range records {
		host := r.FQDN(d.Name)
		switch r.Type {
		case "A", "AAAA", "CNAME":
			if slices.Contains(d.Hosts(), host) {
				return invalid("aliases", "record_conflict")
			}
		}
		if r.Proxied && reserved(host, set) {
			return invalid("name", "reserved_host")
		}
	}
	return nil
}

// reserved reports whether a hostname belongs to the server itself.
func reserved(host string, set *model.Settings) bool {
	return host == set.PanelHost ||
		set.EdgeZone != "" && (host == set.EdgeZone || strings.HasSuffix(host, "."+set.EdgeZone))
}

func (s *server) deleteDomain(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		return entry{"domain.delete", d.Name, ""}, s.Engine.Store.DeleteDomain(ctx, id)
	})
	if err != nil {
		return err
	}
	s.Cache.Purge(id, "") // the next domain may get the same ID
	return c.noContent()
}

// patch changes one thing about a domain that needs no validation, so it also
// works on a domain that today's rules would refuse.
func (s *server) patch(c *call, action string, edit func(*model.Domain)) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		edit(&d)
		return entry{action, d.Name, ""}, s.Engine.Store.UpdateDomain(ctx, &d)
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}

// decodeSwitch reads {"enabled": bool}. The value is required: leaving it out
// must not switch anything off.
func (c *call) decodeSwitch() (bool, error) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.decode(&in); err != nil {
		return false, err
	}
	if in.Enabled == nil {
		return false, errBadJSON
	}
	return *in.Enabled, nil
}

func (s *server) enableDomain(c *call) error {
	on, err := c.decodeSwitch()
	if err != nil {
		return err
	}
	action := "domain.disable"
	if on {
		action = "domain.enable"
	}
	return s.patch(c, action, func(d *model.Domain) { d.Enabled = on })
}

func (s *server) shareDomain(c *call) error {
	on, err := c.decodeSwitch()
	if err != nil {
		return err
	}
	action, token := "domain.unshare", ""
	if on {
		action, token = "domain.share", randomToken(24) // 32 characters
	}
	return s.patch(c, action, func(d *model.Domain) { d.ShareToken = token })
}

func (s *server) resetUsage(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		ds := s.Engine.Snapshot().Domain(id)
		if ds == nil {
			return entry{}, store.ErrNotFound
		}
		ds.ResetUsage()
		return entry{"domain.reset_usage", ds.Name, ""}, s.Engine.Flush(ctx)
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}

func (s *server) checkDomain(c *call) error {
	_, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	if _, err := s.Checker.CheckNow(c.ctx(), ds.ID); err != nil {
		return err
	}
	if err := s.Certs.Retry(c.ctx(), ds.ID); err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, ds.ID)
}

func (s *server) purge(c *call) error {
	_, ds, err := s.domain(c)
	if err != nil {
		return err
	}
	var in struct {
		Path string `json:"path"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if in.Path != "" && in.Path[0] != '/' || len(in.Path) > 2048 {
		return invalid("path", "invalid") // would match nothing
	}
	n := s.Cache.Purge(ds.ID, in.Path)
	if err := s.audit(c.ctx(), c, entry{"domain.purge", ds.Name, in.Path}); err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]int{"purged": n})
}

// ---- certificates

func (s *server) putCert(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	var in struct {
		CertPEM string `json:"cert_pem"`
		KeyPEM  string `json:"key_pem"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		notAfter, reason := s.ParseCert(in.CertPEM, in.KeyPEM, servedHosts(s.Engine.Snapshot(), id), s.now())
		if reason != "" {
			return entry{}, invalid("cert_pem", reason)
		}
		cert := model.CustomCert{DomainID: id, CertPEM: in.CertPEM, KeyPEM: in.KeyPEM, NotAfter: notAfter}
		if err := s.Engine.Store.SaveCustomCert(ctx, cert); err != nil {
			return entry{}, err
		}
		d.TLSMode = model.TLSCustom
		return entry{"domain.cert_upload", d.Name, ""}, s.Engine.Store.UpdateDomain(ctx, &d)
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}

func (s *server) deleteCert(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		d, err := s.Engine.Store.Domain(ctx, id)
		if err != nil {
			return entry{}, err
		}
		// The mode first: a domain must never be left on a certificate that is gone.
		d.TLSMode = model.TLSAuto
		if err := s.Engine.Store.UpdateDomain(ctx, &d); err != nil {
			return entry{}, err
		}
		if err := s.Engine.Store.DeleteCustomCert(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return entry{}, err
		}
		return entry{"domain.cert_delete", d.Name, ""}, nil
	})
	if err != nil {
		return err
	}
	return s.sendDomain(c, http.StatusOK, id)
}
