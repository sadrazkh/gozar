package model

import (
	"errors"
	"net/netip"
	"testing"
)

func settings() *Settings {
	s := DefaultSettings()
	s.EdgeIPv4, s.EdgeZone, s.PanelHost = "198.51.100.1", "cdn.test.net", "panel.test.net"
	return &s
}

func domain() Domain {
	return Domain{Name: "Example.COM.", Origins: []Origin{{Addr: "9.9.9.9"}}}
}

func field(err error) string {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe.Field + ":" + fe.Code
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func TestDomainNormalize(t *testing.T) {
	d := domain()
	d.Aliases = []string{" WWW.example.com ", "www.example.com", "example.com", ""}
	if err := d.Normalize(settings()); err != nil {
		t.Fatal(err)
	}
	if d.Name != "example.com" || len(d.Aliases) != 1 || d.Mode != ModeProxy || d.Quota.ResetDay != 1 {
		t.Errorf("normalized to %+v", d)
	}

	for name, c := range map[string]struct {
		edit func(*Domain)
		want string
	}{
		"bad name":           {func(d *Domain) { d.Name = "http://x.com/" }, "name:invalid_host"},
		"ip as name":         {func(d *Domain) { d.Name = "1.2.3.4" }, "name:invalid_host"},
		"panel host":         {func(d *Domain) { d.Name = "panel.test.net" }, "name:reserved_host"},
		"inside edge zone":   {func(d *Domain) { d.Aliases = []string{"x.cdn.test.net"} }, "name:reserved_host"},
		"no origin":          {func(d *Domain) { d.Origins = nil }, "origins:required"},
		"loopback origin":    {func(d *Domain) { d.Origins[0].Addr = "127.0.0.1" }, "origins:private_address"},
		"mapped loopback":    {func(d *Domain) { d.Origins[0].Addr = "::ffff:127.0.0.1" }, "origins:private_address"},
		"metadata origin":    {func(d *Domain) { d.Origins[0].Addr = "169.254.169.254" }, "origins:private_address"},
		"edge as origin":     {func(d *Domain) { d.Origins[0].Addr = "198.51.100.1" }, "origins:origin_is_edge"},
		"domain as origin":   {func(d *Domain) { d.Origins[0].Addr = "example.com" }, "origins:origin_is_domain"},
		"only backups":       {func(d *Domain) { d.Origins[0].Backup = true }, "origins:no_primary"},
		"redirect loop":      {func(d *Domain) { d.DirectHost = "example.com" }, "direct_host:same_as_domain"},
		"geo without list":   {func(d *Domain) { d.Geo.Mode = GeoOnly }, "geo.countries:required"},
		"redirect to where":  {func(d *Domain) { d.Geo.EdgeAction = EdgeActionRedirect }, "direct_host:required"},
		"throttle to what":   {func(d *Domain) { d.Quota.Action = OverThrottle }, "quota.throttle_kbps:required"},
		"alias outside zone": {func(d *Domain) { d.Mode = ModeNS; d.Aliases = []string{"other.com"} }, "aliases:outside_zone"},
	} {
		d := domain()
		c.edit(&d)
		if got := field(d.Normalize(settings())); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}

	d = domain()
	d.Mode = ModeCNAME
	s := DefaultSettings()
	if got := field(d.Normalize(&s)); got != "mode:edge_zone_missing" {
		t.Errorf("cname without a zone: %q", got)
	}
}

func TestRecordNormalize(t *testing.T) {
	d := domain()
	d.Mode = ModeNS
	d.Aliases = []string{"www.example.com"}
	if err := d.Normalize(settings()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		r             Record
		content, want string
	}{
		{Record{Name: "api.example.com.", Type: "a", Content: "8.8.8.8", Proxied: true}, "8.8.8.8", ""},
		{Record{Name: "@", Type: "MX", Content: "Mail.Example.com.", Priority: 10}, "mail.example.com", ""},
		{Record{Name: "_dmarc", Type: "TXT", Content: "v=DMARC1; p=none"}, "v=DMARC1; p=none", ""},
		{Record{Name: "@", Type: "TXT", Content: `"v=spf1 -all"`}, "v=spf1 -all", ""},
		{Record{Name: "cdn", Type: "A", Content: "8.8.8.8", Proxied: true}, "8.8.8.8", ""},
		{Record{Name: "s1._domainkey", Type: "CNAME", Content: "s1._domainkey.mail.net"}, "s1._domainkey.mail.net", ""},
		{Record{Name: "_sip._tcp", Type: "SRV", Content: "5  5060 sip.example.com."}, "5 5060 sip.example.com", ""},
		{Record{Name: "@", Type: "CAA", Content: `0 issue "letsencrypt.org"`}, `0 issue "letsencrypt.org"`, ""},
		{Record{Name: "*", Type: "A", Content: "8.8.8.8"}, "8.8.8.8", ""},
		{Record{Name: "*", Type: "A", Content: "8.8.8.8", Proxied: true}, "", "proxied:exact_host_only"},
		{Record{Name: "@", Type: "A", Content: "8.8.8.8"}, "", "name:managed_by_origins"},
		{Record{Name: "www", Type: "CNAME", Content: "x.net"}, "", "name:cname_conflict"},
		{Record{Name: "x", Type: "AAAA", Content: "8.8.8.8"}, "", "content:invalid_address"},
		{Record{Name: "x", Type: "A", Content: "10.0.0.1", Proxied: true}, "", "content:private_address"},
		{Record{Name: "x", Type: "A", Content: "10.0.0.1"}, "10.0.0.1", ""},
		{Record{Name: "a b", Type: "A", Content: "8.8.8.8"}, "", "name:invalid_host"},
		{Record{Name: "@", Type: "NS", Content: "ns.x.net"}, "", "name:managed_by_server"},
		{Record{Name: "x", Type: "PTR", Content: "x.net"}, "", "type:invalid"},
	} {
		in := c.r
		if got := field(c.r.Normalize(&d, settings())); got != c.want {
			t.Errorf("%+v: got %q, want %q", in, got, c.want)
		} else if got == "" && c.r.Content != c.content {
			t.Errorf("%+v: content %q", in, c.r.Content)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for a, want := range map[string]bool{
		"8.8.8.8": true, "2a01:4f8::1": true, "10.1.1.1": false, "100.64.0.1": false, "0.0.0.1": false,
		"::1": false, "fe80::1": false, "fd00::1": false, "64:ff9b::7f00:1": false, "2002:7f00:1::": false,
		"224.0.0.1": false, "255.255.255.255": false,
	} {
		if got := PublicAddr(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s: %v", a, got)
		}
	}
}
