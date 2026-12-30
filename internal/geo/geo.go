// Package geo maps addresses to countries with a MaxMind-format (.mmdb)
// database and keeps that database up to date.
package geo

import (
	"cmp"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"

	"gozar/internal/model"
)

// DB is a country database that can be replaced while it is in use. Lookups
// take no locks. A DB without a loaded file knows only the overrides.
type DB struct {
	path   string
	log    *slog.Logger
	client *http.Client
	now    func() time.Time

	maxDownload, maxSize int64
	retryMin, retryMax   time.Duration

	reader atomic.Pointer[maxminddb.Reader]
	pinned atomic.Pointer[pins]
	wake   chan struct{} // tells Run that the source changed

	mu        sync.Mutex // guards what follows
	source    string
	auto      bool
	flight    *flight
	checkedAt int64
	lastErr   string
}

// Open loads the database at path. A missing or broken file is not an error:
// Country answers "" until Update has fetched a good one.
func Open(path string, log *slog.Logger) *DB {
	db := &DB{
		path: path, log: log, client: &http.Client{}, now: time.Now,
		maxDownload: 100 << 20, maxSize: 250 << 20,
		retryMin: time.Minute, retryMax: 6 * time.Hour,
		wake: make(chan struct{}, 1),
	}
	r, err := load(path)
	switch {
	case err == nil:
		db.reader.Store(r)
		log.Info("geo database loaded", "type", r.Metadata.DatabaseType, "built", r.Metadata.BuildTime().UTC().Format(time.DateOnly))
	case errors.Is(err, fs.ErrNotExist):
		log.Info("no geo database yet, every country is unknown", "path", path)
	default:
		db.lastErr = err.Error()
		log.Error("geo database is unusable, every country is unknown", "path", path, "err", err)
	}
	return db
}

// load reads the whole file into memory: Windows cannot replace a mapped file.
func load(path string) (*maxminddb.Reader, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// A tar around a database would open, with every lookup shifted.
	if len(b) > 262 && string(b[257:262]) == "ustar" {
		return nil, errors.New("this is a tar archive, not an .mmdb file")
	}
	r, err := maxminddb.OpenBytes(b)
	if err != nil {
		return nil, err
	}
	return r, probe(r)
}

// probe looks up one address in every IPv4 /16. It rejects damaged files and
// databases that hold something other than countries.
func probe(r *maxminddb.Reader) error {
	found := false
	for i := range 1 << 16 {
		c, err := lookup(r, netip.AddrFrom4([4]byte{byte(i >> 8), byte(i), 0, 1}))
		if err != nil {
			return err
		}
		found = found || c != ""
	}
	if !found {
		return errors.New("the database contains no countries")
	}
	return nil
}

var isoCode = []any{"country", "iso_code"}

func lookup(r *maxminddb.Reader, a netip.Addr) (string, error) {
	var c string
	err := r.Lookup(a).DecodePath(&c, isoCode...)
	if len(c) != 2 || c == "ZZ" { // ZZ is DB-IP's "unknown"
		c = ""
	}
	return c, err
}

// Country returns the upper-case ISO code of an address, "" when it is unknown
// or not a public address. Networks pinned by the admin win over the database.
func (db *DB) Country(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	if p := db.pinned.Load(); p != nil {
		if c, ok := p.find(a); ok {
			return c
		}
	}
	r := db.reader.Load()
	if r == nil || !model.PublicAddr(a) {
		return ""
	}
	// The only expected error is an IPv6 lookup in an IPv4-only database.
	c, _ := lookup(r, a)
	return c
}

// pins are the overrides, indexed for longest-prefix matching.
type pins struct {
	lengths []int // prefix lengths in use, longest first
	country map[netip.Prefix]string
}

func (p *pins) find(a netip.Addr) (string, bool) {
	for _, n := range p.lengths {
		// Lengths beyond a's family fail to make a prefix.
		if prefix, err := a.Prefix(n); err == nil {
			if c, ok := p.country[prefix]; ok {
				return c, true
			}
		}
	}
	return "", false
}

// SetOverrides replaces the networks pinned by the admin. The most specific
// one wins.
func (db *DB) SetOverrides(list []model.GeoOverride) {
	p := &pins{country: make(map[netip.Prefix]string, len(list))}
	for _, o := range list {
		prefix, err := model.ParsePrefix(o.CIDR)
		if err != nil {
			db.log.Warn("ignoring geo override", "cidr", o.CIDR, "err", err)
			continue
		}
		p.country[prefix] = o.Country
		if !slices.Contains(p.lengths, prefix.Bits()) {
			p.lengths = append(p.lengths, prefix.Bits())
		}
	}
	slices.SortFunc(p.lengths, func(a, b int) int { return cmp.Compare(b, a) })
	db.pinned.Store(p)
}

// Info reports the state of the database for the panel.
func (db *DB) Info() model.GeoInfo {
	db.mu.Lock()
	defer db.mu.Unlock()
	info := model.GeoInfo{CheckedAt: db.checkedAt, LastError: db.lastErr}
	if r := db.reader.Load(); r != nil {
		info.Loaded = true
		info.Type = r.Metadata.DatabaseType
		info.BuiltAt = r.Metadata.BuildTime().Unix()
	}
	return info
}
