// Package model holds the types shared by every part of Gozar. The JSON tags
// are the panel's API contract: see docs/API.md.
//
// All timestamps are unix seconds, all sizes are bytes.
package model

// Mode is how a customer connects a domain to this server.
type Mode string

const (
	// ModeProxy: the customer points an A record at the edge. Every visitor
	// reaches the edge, whatever the geo policy says.
	ModeProxy Mode = "proxy"
	// ModeCNAME: the customer points a CNAME at <slug>.<edge zone>, so our DNS
	// decides per visitor. Not possible on a zone apex.
	ModeCNAME Mode = "cname"
	// ModeNS: the customer delegates the whole zone to our name servers.
	ModeNS Mode = "ns"
)

// Geo policy modes.
const (
	GeoOff    = "off"    // everybody goes through the edge
	GeoOnly   = "only"   // only the listed countries go through the edge
	GeoExcept = "except" // everybody but the listed countries
)

// Where a visitor whose country is unknown goes.
const (
	UnknownEdge   = "edge"
	UnknownDirect = "direct"
)

// What the edge does with a visitor who should have gone direct but arrived.
const (
	EdgeActionProxy    = "proxy"
	EdgeActionRedirect = "redirect" // to Domain.DirectHost
	EdgeActionBlock    = "block"
)

// Quota periods.
const (
	PeriodDaily   = "daily"
	PeriodMonthly = "monthly" // resets on Quota.ResetDay
	Period30Days  = "30d"     // rolling 30-day packages from the last reset
	PeriodTotal   = "total"   // never resets by itself
)

// What happens once the quota is used up or the domain has expired.
const (
	OverDirect   = "direct"   // send visitors to the origin
	OverBlock    = "block"    // stop serving
	OverThrottle = "throttle" // keep serving at Quota.ThrottleKbps
)

// TLS modes.
const (
	TLSAuto   = "auto"   // Let's Encrypt
	TLSCustom = "custom" // certificate uploaded in the panel
	TLSOff    = "off"    // plain HTTP only
)

// Origin is one real server behind a domain.
type Origin struct {
	Addr   string `json:"addr"` // IP address or hostname
	Port   int    `json:"port"` // 0 = default port of the origin scheme
	Backup bool   `json:"backup"`
}

// GeoPolicy decides which visitors use the edge.
type GeoPolicy struct {
	Mode       string   `json:"mode"`
	Countries  []string `json:"countries"` // ISO 3166-1 alpha-2, upper case
	Unknown    string   `json:"unknown"`
	EdgeAction string   `json:"edge_action"`
}

// QuotaPolicy limits the traffic of a domain. Bytes == 0 means unlimited.
type QuotaPolicy struct {
	Bytes        int64  `json:"bytes"`
	Period       string `json:"period"`
	ResetDay     int    `json:"reset_day"` // 1..28, monthly only
	Action       string `json:"action"`
	ThrottleKbps int64  `json:"throttle_kbps"` // kilobits per second
}

// Limits are per-domain protections. Zero values mean "no limit".
type Limits struct {
	BandwidthKbps    int64    `json:"bandwidth_kbps"` // shared by the whole domain
	RPSPerIP         int      `json:"rps_per_ip"`
	MaxConns         int      `json:"max_conns"`
	BlockedCIDRs     []string `json:"blocked_cidrs"`
	BlockedCountries []string `json:"blocked_countries"`
}

// CachePolicy controls the edge cache.
type CachePolicy struct {
	Enabled bool `json:"enabled"`
	TTL     int  `json:"ttl"` // seconds for static files without Cache-Control; 0 = 4h
}

// Domain is one customer domain with everything the admin can set on it.
type Domain struct {
	ID      int64    `json:"id"`
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"` // further exact hostnames, e.g. www.example.com
	Mode    Mode     `json:"mode"`
	Slug    string   `json:"slug"` // label under the edge zone, generated
	Enabled bool     `json:"enabled"`
	Note    string   `json:"note"`

	Origins         []Origin `json:"origins"`
	OriginScheme    string   `json:"origin_scheme"`     // http | https
	OriginHost      string   `json:"origin_host"`       // Host header sent to the origin; "" = visitor's
	OriginTLSVerify bool     `json:"origin_tls_verify"` // verify the origin's certificate
	DirectHost      string   `json:"direct_host"`       // hostname that reaches the origin directly
	TLSMode         string   `json:"tls_mode"`
	ForceHTTPS      bool     `json:"force_https"`

	Geo       GeoPolicy   `json:"geo"`
	Quota     QuotaPolicy `json:"quota"`
	ExpiresAt int64       `json:"expires_at"` // 0 = never
	Limits    Limits      `json:"limits"`
	Cache     CachePolicy `json:"cache"`

	ShareToken string `json:"share_token"` // "" = no public usage page
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// Hosts returns the domain's name followed by its aliases.
func (d *Domain) Hosts() []string {
	return append([]string{d.Name}, d.Aliases...)
}

// Record is a DNS record of a domain in ModeNS. Name is relative to the
// domain, "@" for the apex. Records for the domain name itself and its aliases
// (A/AAAA) are synthesised from the origins and are never stored.
type Record struct {
	ID       int64  `json:"id"`
	DomainID int64  `json:"domain_id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // A AAAA CNAME MX TXT SRV CAA NS
	Content  string `json:"content"`
	TTL      int    `json:"ttl"`
	Priority int    `json:"priority"` // MX and SRV
	Proxied  bool   `json:"proxied"`  // A and AAAA only: route through the edge under the domain's policy
}

// Usage is the traffic counted in the current quota period.
type Usage struct {
	DomainID    int64 `json:"-"`
	Anchor      int64 `json:"-"` // start of the first 30-day package
	PeriodStart int64 `json:"period_start"`
	BytesIn     int64 `json:"bytes_in"`  // visitor -> edge
	BytesOut    int64 `json:"bytes_out"` // edge -> visitor
	AlertLevel  int   `json:"-"`         // 0, 1 = warned, 2 = exhausted
}

// GeoOverride pins a network to a country when the GeoIP database is wrong.
type GeoOverride struct {
	CIDR    string `json:"cidr"`
	Country string `json:"country"`
}

// NotifySettings configures quota alerts.
type NotifySettings struct {
	WarnPercent      int    `json:"warn_percent"`
	WebhookURL       string `json:"webhook_url"`
	TelegramToken    string `json:"telegram_token"` // write-only through the API
	TelegramTokenSet bool   `json:"telegram_token_set"`
	TelegramChatID   string `json:"telegram_chat_id"`
}

// Settings is the server-wide configuration edited in the panel.
type Settings struct {
	BrandName   string `json:"brand_name"`
	DefaultLang string `json:"default_lang"` // fa | en, for visitors whose browser asks for neither
	SupportText string `json:"support_text"` // shown to visitors on block pages

	EdgeIPv4 string `json:"edge_ipv4"`
	EdgeIPv6 string `json:"edge_ipv6"`
	EdgeZone string `json:"edge_zone"` // e.g. cdn.example.com, delegated to this server
	NS1      string `json:"ns1"`       // names customers delegate to; "" = ns1.<edge zone>
	NS2      string `json:"ns2"`
	DNSTTL   int    `json:"dns_ttl"`

	PanelHost   string `json:"panel_host"`
	ACMEEmail   string `json:"acme_email"`
	ACMEStaging bool   `json:"acme_staging"`

	Timezone    string `json:"timezone"`
	QuotaCounts string `json:"quota_counts"` // both | down

	GeoAutoUpdate bool          `json:"geo_auto_update"`
	GeoURL        string        `json:"geo_url"` // {YYYY-MM} is replaced by the month
	GeoOverrides  []GeoOverride `json:"geo_overrides"`

	CacheMaxMB          int64          `json:"cache_max_mb"`
	AllowPrivateOrigins bool           `json:"allow_private_origins"`
	Notify              NotifySettings `json:"notify"`
}

// Values of Settings.QuotaCounts.
const (
	CountBoth = "both"
	CountDown = "down"
)

// DefaultGeoURL is DB-IP's free country database (CC BY 4.0, attribution shown
// in the panel).
const DefaultGeoURL = "https://download.db-ip.com/free/dbip-country-lite-{YYYY-MM}.mmdb.gz"

// DefaultSettings is what a fresh install starts from.
func DefaultSettings() Settings {
	return Settings{
		BrandName:     "Gozar",
		DefaultLang:   "fa",
		DNSTTL:        60,
		Timezone:      "Asia/Tehran",
		QuotaCounts:   CountBoth,
		GeoAutoUpdate: true,
		GeoURL:        DefaultGeoURL,
		GeoOverrides:  []GeoOverride{},
		CacheMaxMB:    2048,
		Notify:        NotifySettings{WarnPercent: 80},
	}
}

// NameServers returns the two name server names customers delegate to.
func (s *Settings) NameServers() (string, string) {
	n1, n2 := s.NS1, s.NS2
	if n1 == "" && s.EdgeZone != "" {
		n1 = "ns1." + s.EdgeZone
	}
	if n2 == "" && s.EdgeZone != "" {
		n2 = "ns2." + s.EdgeZone
	}
	return n1, n2
}

// CNAMETarget returns the name a customer points a CNAME at.
func (s *Settings) CNAMETarget(d *Domain) string {
	if s.EdgeZone == "" || d.Slug == "" {
		return ""
	}
	return d.Slug + "." + s.EdgeZone
}

// Admin is a panel user.
type Admin struct {
	ID       int64
	Username string
	PassHash string
}

// Session is a logged-in browser. The token itself is never stored.
type Session struct {
	ID        int64  `json:"id"`
	AdminID   int64  `json:"-"`
	TokenHash string `json:"-"`
	IP        string `json:"ip"`
	UserAgent string `json:"user_agent"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	Current   bool   `json:"current"`
}

// AuditEntry is one admin action.
type AuditEntry struct {
	ID     int64  `json:"id"`
	At     int64  `json:"at"`
	Actor  string `json:"actor"`
	IP     string `json:"ip"`
	Action string `json:"action"` // e.g. domain.create
	Target string `json:"target"`
	Detail string `json:"detail"`
}

// CustomCert is a certificate uploaded for a domain.
type CustomCert struct {
	DomainID int64
	CertPEM  string
	KeyPEM   string
	NotAfter int64
}

// CertStatus describes the certificate of one hostname.
type CertStatus struct {
	Host      string `json:"host"`
	State     string `json:"state"` // none | waiting_dns | issuing | valid | failed | custom | off
	Issuer    string `json:"issuer"`
	NotAfter  int64  `json:"not_after"`
	LastError string `json:"last_error"`
}

// ServerID stands for this server itself where the ID of a domain is expected:
// its own names, the panel and the edge zone, are checked like those of a domain.
const ServerID int64 = 0

// DNSStatus says whether the customer's DNS points here.
type DNSStatus struct {
	State     string    `json:"state"` // unknown | ok | partial | wrong | error
	CheckedAt int64     `json:"checked_at"`
	Hosts     []DNSHost `json:"hosts"`
}

// DNSHost is the check result of one hostname.
type DNSHost struct {
	Host  string   `json:"host"`
	OK    bool     `json:"ok"`
	Found []string `json:"found"` // what public DNS answers now
	Error string   `json:"error"`
}

// OriginHealth is the last health check of one origin.
type OriginHealth struct {
	Addr      string   `json:"addr"`
	Port      int      `json:"port"`
	Up        bool     `json:"up"`
	LatencyMS int      `json:"latency_ms"`
	CheckedAt int64    `json:"checked_at"`
	Error     string   `json:"error"`
	IPs       []string `json:"ips"`
}

// GeoInfo describes the loaded GeoIP database.
type GeoInfo struct {
	Loaded    bool   `json:"loaded"`
	Type      string `json:"type"`
	BuiltAt   int64  `json:"built_at"`
	CheckedAt int64  `json:"checked_at"`
	LastError string `json:"last_error"`
}

// CacheStats describes the edge cache.
type CacheStats struct {
	Entries int64 `json:"entries"`
	Bytes   int64 `json:"bytes"`
	MaxByte int64 `json:"max_bytes"`
}

// RequestLog is one line of the live request view.
type RequestLog struct {
	At       int64  `json:"at"` // unix milliseconds
	Host     string `json:"host"`
	Method   string `json:"method"`
	Path     string `json:"path"` // without the query string
	Status   int    `json:"status"`
	Bytes    int64  `json:"bytes"`
	Duration int64  `json:"duration_ms"`
	IP       string `json:"ip"`
	Country  string `json:"country"`
	Cache    string `json:"cache"`  // HIT | MISS | BYPASS | ""
	Action   string `json:"action"` // proxy | redirect | block | throttle
	Reason   string `json:"reason"`
}

// HourPoint is one bucket of a traffic series.
type HourPoint struct {
	At       int64 `json:"at"`
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
	Requests int64 `json:"requests"`
	Hits     int64 `json:"hits"`
	HitBytes int64 `json:"hit_bytes"`
	Err4xx   int64 `json:"err_4xx"`
	Err5xx   int64 `json:"err_5xx"`
}

// CountryPoint is the traffic of one country over a range.
type CountryPoint struct {
	Country  string `json:"country"` // "" = unknown
	Requests int64  `json:"requests"`
	Bytes    int64  `json:"bytes"`
}

// DNSPoint counts how our DNS answered visitors of one country.
type DNSPoint struct {
	Country string `json:"country"`
	Edge    int64  `json:"edge"`
	Direct  int64  `json:"direct"`
}

// DomainTotal is one row of the top-domains list.
type DomainTotal struct {
	DomainID int64  `json:"domain_id"`
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Requests int64  `json:"requests"`
}

// TrafficDelta is what the engine flushes to the store for one domain.
type TrafficDelta struct {
	DomainID  int64
	Hour      HourPoint // At = start of the hour
	Day       int64     // start of the UTC day, for the per-country tables
	Countries []CountryPoint
	DNS       []DNSPoint
	Usage     Usage // absolute values, not a delta
}

// Alert is raised when a domain crosses a quota threshold or expires.
type Alert struct {
	Kind    string `json:"kind"` // quota_warn | quota_over | expired | test
	Domain  string `json:"domain"`
	Used    int64  `json:"used"`
	Limit   int64  `json:"limit"`
	Percent int    `json:"percent"`
	Action  string `json:"action"`
	At      int64  `json:"at"`
}
