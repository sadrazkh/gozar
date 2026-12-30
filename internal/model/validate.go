package model

import (
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the server may have no zoneinfo installed
)

// FieldError is a validation failure of one input field. Code is stable and
// translated by the panel; Field is the JSON path, e.g. "quota.bytes".
type FieldError struct {
	Field string `json:"field"`
	Code  string `json:"code"`
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Code }

func bad(field, code string) error { return &FieldError{Field: field, Code: code} }

// NormalizeHost lower-cases a hostname and strips spaces and the root dot.
func NormalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// ValidHost reports whether h is a normalized hostname with at least two
// labels. Underscores are refused: they are not valid in hostnames.
func ValidHost(h string) bool {
	if len(h) == 0 || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if !validLabel(l, false) {
			return false
		}
	}
	// An all-numeric last label would be an IP address.
	last := labels[len(labels)-1]
	return strings.ContainsFunc(last, func(r rune) bool { return r < '0' || r > '9' })
}

func validLabel(l string, underscore bool) bool {
	if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, r := range l {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		case r == '_' && underscore:
		default:
			return false
		}
	}
	return true
}

func validCountry(c string) bool {
	return len(c) == 2 && c[0] >= 'A' && c[0] <= 'Z' && c[1] >= 'A' && c[1] <= 'Z'
}

func oneOf(v string, allowed ...string) bool { return slices.Contains(allowed, v) }

func setDefault(v *string, def string) {
	if *v == "" {
		*v = def
	}
}

func normCountries(field string, in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, c := range in {
		c = strings.ToUpper(strings.TrimSpace(c))
		if !validCountry(c) {
			return nil, bad(field, "invalid_country")
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// ParsePrefix accepts a CIDR or a single address.
func ParsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// PublicAddr reports whether a is usable as an origin on the internet. It
// keeps the proxy from being pointed at its own host or a private network.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() ||
		a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64: embeds an IPv4 address
	netip.MustParsePrefix("2002::/16"),    // 6to4: likewise
}

// Normalize cleans up d in place, fills defaults and validates it against the
// server settings. The returned error is a *FieldError.
func (d *Domain) Normalize(s *Settings) error {
	d.Name = NormalizeHost(d.Name)
	if !ValidHost(d.Name) {
		return bad("name", "invalid_host")
	}
	if len(d.Note) > 1000 {
		return bad("note", "too_long")
	}

	seen := map[string]bool{d.Name: true}
	aliases := make([]string, 0, len(d.Aliases))
	for _, a := range d.Aliases {
		if a = NormalizeHost(a); a == "" || seen[a] {
			continue
		}
		if !ValidHost(a) {
			return bad("aliases", "invalid_host")
		}
		if d.Mode == ModeNS && !strings.HasSuffix(a, "."+d.Name) {
			return bad("aliases", "outside_zone")
		}
		seen[a] = true
		aliases = append(aliases, a)
	}
	if len(aliases) > 100 {
		return bad("aliases", "too_many")
	}
	d.Aliases = aliases

	setDefault((*string)(&d.Mode), string(ModeProxy))
	if !oneOf(string(d.Mode), string(ModeProxy), string(ModeCNAME), string(ModeNS)) {
		return bad("mode", "invalid")
	}
	if d.Mode != ModeProxy && s.EdgeZone == "" && (d.Mode == ModeCNAME || s.NS1 == "") {
		return bad("mode", "edge_zone_missing")
	}
	for _, h := range d.Hosts() {
		if s.Reserved(h) {
			return bad("name", "reserved_host")
		}
	}

	setDefault(&d.OriginScheme, "http")
	if !oneOf(d.OriginScheme, "http", "https") {
		return bad("origin_scheme", "invalid")
	}
	if err := d.normalizeOrigins(s); err != nil {
		return err
	}
	if d.OriginHost = NormalizeHost(d.OriginHost); d.OriginHost != "" && !ValidHost(d.OriginHost) {
		return bad("origin_host", "invalid_host")
	}
	if d.DirectHost = NormalizeHost(d.DirectHost); d.DirectHost != "" {
		if !ValidHost(d.DirectHost) {
			return bad("direct_host", "invalid_host")
		}
		if seen[d.DirectHost] {
			return bad("direct_host", "same_as_domain") // would redirect in a loop
		}
	}

	setDefault(&d.TLSMode, TLSAuto)
	if !oneOf(d.TLSMode, TLSAuto, TLSCustom, TLSOff) {
		return bad("tls_mode", "invalid")
	}
	if d.TLSMode == TLSOff {
		d.ForceHTTPS = false
	}

	if err := d.normalizeGeo(); err != nil {
		return err
	}
	if err := d.normalizeQuota(); err != nil {
		return err
	}
	return d.normalizeLimits()
}

func (d *Domain) normalizeOrigins(s *Settings) error {
	if len(d.Origins) == 0 {
		return bad("origins", "required")
	}
	if len(d.Origins) > 16 {
		return bad("origins", "too_many")
	}
	primary := false
	for i := range d.Origins {
		o := &d.Origins[i]
		if o.Port < 0 || o.Port > 65535 {
			return bad("origins", "invalid_port")
		}
		o.Addr = strings.Trim(NormalizeHost(o.Addr), "[]")
		if a, err := netip.ParseAddr(o.Addr); err == nil {
			a = a.Unmap()
			if a.Zone() != "" || (!s.AllowPrivateOrigins && !PublicAddr(a)) {
				return bad("origins", "private_address")
			}
			if s.IsEdge(a) {
				return bad("origins", "origin_is_edge")
			}
			o.Addr = a.String()
		} else if !ValidHost(o.Addr) {
			return bad("origins", "invalid_address")
		} else if slices.Contains(d.Hosts(), o.Addr) {
			return bad("origins", "origin_is_domain") // resolves back to the edge
		}
		primary = primary || !o.Backup
	}
	if !primary {
		return bad("origins", "no_primary")
	}
	return nil
}

func (d *Domain) normalizeGeo() (err error) {
	g := &d.Geo
	setDefault(&g.Mode, GeoOff)
	setDefault(&g.Unknown, UnknownEdge)
	setDefault(&g.EdgeAction, EdgeActionProxy)
	if !oneOf(g.Mode, GeoOff, GeoOnly, GeoExcept) {
		return bad("geo.mode", "invalid")
	}
	if !oneOf(g.Unknown, UnknownEdge, UnknownDirect) {
		return bad("geo.unknown", "invalid")
	}
	if !oneOf(g.EdgeAction, EdgeActionProxy, EdgeActionRedirect, EdgeActionBlock) {
		return bad("geo.edge_action", "invalid")
	}
	if g.EdgeAction == EdgeActionRedirect && d.DirectHost == "" {
		return bad("direct_host", "required")
	}
	if g.Countries, err = normCountries("geo.countries", g.Countries); err != nil {
		return err
	}
	if g.Mode != GeoOff && len(g.Countries) == 0 {
		return bad("geo.countries", "required")
	}
	return nil
}

func (d *Domain) normalizeQuota() error {
	q := &d.Quota
	setDefault(&q.Period, PeriodMonthly)
	setDefault(&q.Action, OverDirect)
	if q.Bytes < 0 {
		return bad("quota.bytes", "invalid")
	}
	if !oneOf(q.Period, PeriodDaily, PeriodMonthly, Period30Days, PeriodTotal) {
		return bad("quota.period", "invalid")
	}
	if q.ResetDay == 0 {
		q.ResetDay = 1
	}
	if q.ResetDay < 1 || q.ResetDay > 28 {
		return bad("quota.reset_day", "invalid")
	}
	if !oneOf(q.Action, OverDirect, OverBlock, OverThrottle) {
		return bad("quota.action", "invalid")
	}
	if q.ThrottleKbps < 0 || (q.Action == OverThrottle && q.ThrottleKbps == 0) {
		return bad("quota.throttle_kbps", "required")
	}
	if d.ExpiresAt < 0 {
		return bad("expires_at", "invalid")
	}
	return nil
}

func (d *Domain) normalizeLimits() (err error) {
	l := &d.Limits
	if l.BandwidthKbps < 0 {
		return bad("limits.bandwidth_kbps", "invalid")
	}
	if l.RPSPerIP < 0 {
		return bad("limits.rps_per_ip", "invalid")
	}
	if l.MaxConns < 0 {
		return bad("limits.max_conns", "invalid")
	}
	if len(l.BlockedCIDRs) > 1000 {
		return bad("limits.blocked_cidrs", "too_many")
	}
	cidrs := make([]string, 0, len(l.BlockedCIDRs))
	for _, c := range l.BlockedCIDRs {
		if strings.TrimSpace(c) == "" {
			continue
		}
		p, err := ParsePrefix(c)
		if err != nil {
			return bad("limits.blocked_cidrs", "invalid_cidr")
		}
		cidrs = append(cidrs, p.String())
	}
	l.BlockedCIDRs = cidrs
	if l.BlockedCountries, err = normCountries("limits.blocked_countries", l.BlockedCountries); err != nil {
		return err
	}
	if d.Cache.TTL < 0 || d.Cache.TTL > 365*24*3600 {
		return bad("cache.ttl", "invalid")
	}
	return nil
}

// FQDN returns the absolute (dotless) name of a record in zone.
func (r *Record) FQDN(zone string) string {
	if r.Name == "@" || r.Name == "" {
		return zone
	}
	return r.Name + "." + zone
}

// Normalize cleans up and validates a record of domain d.
func (r *Record) Normalize(d *Domain, s *Settings) error {
	r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
	r.Name = NormalizeHost(r.Name)
	if r.Name == d.Name || r.Name == "" {
		r.Name = "@"
	}
	r.Name = strings.TrimSuffix(r.Name, "."+d.Name)
	if r.Name != "@" {
		for i, l := range strings.Split(r.Name, ".") {
			if l == "*" && i == 0 {
				continue
			}
			if !validLabel(l, true) {
				return bad("name", "invalid_host")
			}
		}
		if len(r.FQDN(d.Name)) > 253 {
			return bad("name", "too_long")
		}
	}
	if r.TTL == 0 {
		r.TTL = 300
	}
	if r.TTL < 30 || r.TTL > 86400 {
		return bad("ttl", "invalid")
	}
	if r.Priority < 0 || r.Priority > 65535 {
		return bad("priority", "invalid")
	}
	if r.Type != "MX" && r.Type != "SRV" {
		r.Priority = 0
	}

	fqdn := r.FQDN(d.Name)
	managed := slices.Contains(d.Hosts(), fqdn)
	r.Content = strings.TrimSpace(r.Content)
	host := func(v string) (string, bool) {
		v = NormalizeHost(v)
		labels := strings.Split(v, ".")
		for _, l := range labels {
			if !validLabel(l, true) {
				return "", false
			}
		}
		return v, len(labels) > 1 && len(v) <= 253
	}

	switch r.Type {
	case "A", "AAAA":
		if managed {
			return bad("name", "managed_by_origins")
		}
		a, err := netip.ParseAddr(r.Content)
		if err != nil || a.Zone() != "" || a.Is4() != (r.Type == "A") {
			return bad("content", "invalid_address")
		}
		if r.Proxied {
			if strings.HasPrefix(r.Name, "*") || !ValidHost(fqdn) {
				return bad("proxied", "exact_host_only")
			}
			if s.Reserved(fqdn) {
				return bad("name", "reserved_host")
			}
			if s.IsEdge(a) {
				return bad("content", "origin_is_edge")
			}
			if !s.AllowPrivateOrigins && !PublicAddr(a) {
				return bad("content", "private_address")
			}
		}
		r.Content = a.String()
	case "CNAME":
		if managed || r.Name == "@" {
			return bad("name", "cname_conflict")
		}
		h, ok := host(r.Content)
		if !ok {
			return bad("content", "invalid_host")
		}
		if h == fqdn {
			return bad("content", "self_reference")
		}
		r.Content = h
	case "NS":
		if r.Name == "@" {
			return bad("name", "managed_by_server")
		}
		h, ok := host(r.Content)
		if !ok {
			return bad("content", "invalid_host")
		}
		r.Content = h
	case "MX":
		h, ok := host(r.Content)
		if !ok {
			return bad("content", "invalid_host")
		}
		r.Content = h
	case "TXT":
		// Other panels show TXT values in quotes. Served as part of the value,
		// they would break SPF and DKIM.
		if c := r.Content; len(c) >= 2 && c[0] == '"' && c[len(c)-1] == '"' && !strings.Contains(c[1:len(c)-1], `"`) {
			r.Content = c[1 : len(c)-1]
		}
		if r.Content == "" || len(r.Content) > 4096 || strings.ContainsAny(r.Content, "\r\n\x00") {
			return bad("content", "invalid")
		}
	case "SRV": // "weight port target"
		var weight, port int
		var target string
		if n, err := fmt.Sscanf(r.Content, "%d %d %s", &weight, &port, &target); n != 3 || err != nil ||
			weight < 0 || weight > 65535 || port < 0 || port > 65535 {
			return bad("content", "invalid_srv")
		}
		h, ok := host(target)
		if !ok {
			return bad("content", "invalid_srv")
		}
		r.Content = fmt.Sprintf("%d %d %s", weight, port, h)
	case "CAA": // `0 issue "letsencrypt.org"`
		var flag int
		var tag, value string
		if n, err := fmt.Sscanf(r.Content, "%d %s %q", &flag, &tag, &value); n != 3 || err != nil ||
			flag < 0 || flag > 255 || !oneOf(tag, "issue", "issuewild", "iodef") {
			return bad("content", "invalid_caa")
		}
		r.Content = fmt.Sprintf("%d %s %q", flag, tag, value)
	default:
		return bad("type", "invalid")
	}
	if r.Type != "A" && r.Type != "AAAA" {
		r.Proxied = false
	}
	return nil
}

// Reserved reports whether a hostname belongs to this server itself: the panel
// or anything in the edge zone.
func (s *Settings) Reserved(host string) bool {
	return host == s.PanelHost ||
		(s.EdgeZone != "" && (host == s.EdgeZone || strings.HasSuffix(host, "."+s.EdgeZone)))
}

// IsEdge reports whether a is one of this server's public addresses.
func (s *Settings) IsEdge(a netip.Addr) bool {
	str := a.Unmap().String()
	return str == s.EdgeIPv4 || str == s.EdgeIPv6
}

// Location returns the time zone quotas reset in.
func (s *Settings) Location() *time.Location {
	if loc, err := time.LoadLocation(s.Timezone); err == nil && s.Timezone != "" {
		return loc
	}
	return time.UTC
}

// Normalize cleans up and validates the settings.
func (s *Settings) Normalize() error {
	if s.BrandName = strings.TrimSpace(s.BrandName); s.BrandName == "" {
		s.BrandName = DefaultSettings().BrandName
	}
	if len(s.BrandName) > 100 {
		return bad("brand_name", "too_long")
	}
	setDefault(&s.DefaultLang, "fa")
	if !oneOf(s.DefaultLang, "fa", "en") {
		return bad("default_lang", "invalid")
	}
	if len(s.SupportText) > 1000 {
		return bad("support_text", "too_long")
	}
	for _, f := range []struct {
		field string
		v     *string
		v4    bool
	}{{"edge_ipv4", &s.EdgeIPv4, true}, {"edge_ipv6", &s.EdgeIPv6, false}} {
		if *f.v = strings.TrimSpace(*f.v); *f.v == "" {
			continue
		}
		a, err := netip.ParseAddr(*f.v)
		if err != nil || a.Is4() != f.v4 || a.Zone() != "" {
			return bad(f.field, "invalid_address")
		}
		*f.v = a.String()
	}
	for _, f := range []struct {
		field string
		v     *string
	}{{"edge_zone", &s.EdgeZone}, {"ns1", &s.NS1}, {"ns2", &s.NS2}, {"panel_host", &s.PanelHost}} {
		if *f.v = NormalizeHost(*f.v); *f.v != "" && !ValidHost(*f.v) {
			return bad(f.field, "invalid_host")
		}
	}
	if s.EdgeZone != "" && s.EdgeIPv4 == "" {
		return bad("edge_ipv4", "required")
	}
	if s.ACMEEmail = strings.TrimSpace(s.ACMEEmail); s.ACMEEmail != "" && !strings.Contains(s.ACMEEmail, "@") {
		return bad("acme_email", "invalid")
	}
	if s.DNSTTL == 0 {
		s.DNSTTL = 60
	}
	if s.DNSTTL < 10 || s.DNSTTL > 3600 {
		return bad("dns_ttl", "invalid")
	}
	setDefault(&s.Timezone, "Asia/Tehran")
	if _, err := time.LoadLocation(s.Timezone); err != nil {
		return bad("timezone", "invalid")
	}
	setDefault(&s.QuotaCounts, CountBoth)
	if !oneOf(s.QuotaCounts, CountBoth, CountDown) {
		return bad("quota_counts", "invalid")
	}
	setDefault(&s.GeoURL, DefaultGeoURL)
	if !validURL(s.GeoURL) {
		return bad("geo_url", "invalid_url")
	}
	overrides := make([]GeoOverride, 0, len(s.GeoOverrides))
	for _, o := range s.GeoOverrides {
		p, err := ParsePrefix(o.CIDR)
		if err != nil {
			return bad("geo_overrides", "invalid_cidr")
		}
		c := strings.ToUpper(strings.TrimSpace(o.Country))
		if !validCountry(c) {
			return bad("geo_overrides", "invalid_country")
		}
		overrides = append(overrides, GeoOverride{CIDR: p.String(), Country: c})
	}
	s.GeoOverrides = overrides
	if s.CacheMaxMB < 0 {
		return bad("cache_max_mb", "invalid")
	}
	if s.Notify.WarnPercent == 0 {
		s.Notify.WarnPercent = 80
	}
	if s.Notify.WarnPercent < 1 || s.Notify.WarnPercent > 99 {
		return bad("notify.warn_percent", "invalid")
	}
	if s.Notify.WebhookURL = strings.TrimSpace(s.Notify.WebhookURL); s.Notify.WebhookURL != "" && !validURL(s.Notify.WebhookURL) {
		return bad("notify.webhook_url", "invalid_url")
	}
	s.Notify.TelegramToken = strings.TrimSpace(s.Notify.TelegramToken)
	s.Notify.TelegramChatID = strings.TrimSpace(s.Notify.TelegramChatID)
	s.Notify.TelegramTokenSet = s.Notify.TelegramToken != ""
	return nil
}

func validURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}
