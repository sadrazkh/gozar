package geo

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/ports"
)

var (
	_ engine.Locator = (*DB)(nil)
	_ ports.Geo      = (*DB)(nil)

	quiet = slog.New(slog.DiscardHandler)
	today = time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)
)

func country(iso string) mmdbtype.Map {
	return mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String(iso)}}
}

// build makes a small database. The default networks are 5.160.0.0/16 and
// 2a01:4f8::/32.
func build(t *testing.T, opts mmdbwriter.Options, networks map[string]mmdbtype.Map) []byte {
	t.Helper()
	if opts.DatabaseType == "" {
		opts.DatabaseType = "DBIP-Country-Lite"
	}
	if opts.BuildEpoch == 0 {
		opts.BuildEpoch = today.Unix()
	}
	if networks == nil {
		networks = map[string]mmdbtype.Map{"5.160.0.0/16": country("IR"), "2a01:4f8::/32": country("DE")}
	}
	tree, err := mmdbwriter.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	for cidr, v := range networks {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.Insert(n, v); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if _, err := tree.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func zipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func open(t *testing.T, existing []byte) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "geo.mmdb")
	if existing != nil {
		if err := os.WriteFile(path, existing, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db := Open(path, quiet)
	db.now = func() time.Time { return today }
	db.retryMin, db.retryMax = time.Millisecond, 4*time.Millisecond
	return db
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func serveBytes(t *testing.T, b []byte) string {
	return serve(t, func(w http.ResponseWriter, _ *http.Request) { w.Write(b) })
}

func wantCountry(t *testing.T, db *DB, ip, want string) {
	t.Helper()
	if got := db.Country(netip.MustParseAddr(ip)); got != want {
		t.Errorf("Country(%s) = %q, want %q", ip, got, want)
	}
}

func TestLookupAcrossDatabaseLayouts(t *testing.T) {
	t.Parallel()
	city := country("IR")
	city["city"] = mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String("Tehran")}}
	city["registered_country"] = mmdbtype.Map{"iso_code": mmdbtype.String("NL")}
	for name, b := range map[string][]byte{
		"country":   build(t, mmdbwriter.Options{RecordSize: 24}, nil),
		"city":      build(t, mmdbwriter.Options{DatabaseType: "GeoLite2-City", RecordSize: 28}, map[string]mmdbtype.Map{"5.160.0.0/16": city}),
		"ipv4 only": build(t, mmdbwriter.Options{IPVersion: 4}, map[string]mmdbtype.Map{"5.160.0.0/16": country("IR")}),
	} {
		db := open(t, b)
		if !db.Info().Loaded {
			t.Fatalf("%s: not loaded: %+v", name, db.Info())
		}
		wantCountry(t, db, "5.160.3.4", "IR")
		wantCountry(t, db, "::ffff:5.160.3.4", "IR")
		wantCountry(t, db, "8.8.8.8", "")
		wantCountry(t, db, "2001:4860::1", "")
	}
	db := open(t, build(t, mmdbwriter.Options{}, nil))
	wantCountry(t, db, "2a01:4f8::1", "DE")
	if got := db.Country(netip.Addr{}); got != "" {
		t.Errorf("invalid address is in %q", got)
	}
}

func TestPrivateAndUnknownAddressesHaveNoCountry(t *testing.T) {
	t.Parallel()
	db := open(t, build(t, mmdbwriter.Options{IncludeReservedNetworks: true}, map[string]mmdbtype.Map{
		"10.0.0.0/8": country("US"), "127.0.0.0/8": country("US"), "fc00::/7": country("US"),
		"1.0.0.0/16": country("ZZ"), "5.160.0.0/16": country("IR"),
	}))
	for _, ip := range []string{"10.1.2.3", "127.0.0.1", "fd00::1", "::1", "1.0.0.1"} {
		wantCountry(t, db, ip, "")
	}
}

func TestMostSpecificOverrideWins(t *testing.T) {
	t.Parallel()
	list := []model.GeoOverride{
		{CIDR: "5.160.0.0/16", Country: "DE"}, {CIDR: "5.160.7.0/24", Country: "TR"}, {CIDR: "5.160.7.9", Country: "FR"},
		{CIDR: "10.0.0.0/8", Country: "IR"}, {CIDR: "2a01:4f8:1::/48", Country: "IR"},
	}
	for name, db := range map[string]*DB{
		"with a database": open(t, build(t, mmdbwriter.Options{}, nil)),
		"without one":     open(t, nil),
	} {
		t.Run(name, func(t *testing.T) {
			db.SetOverrides(list)
			wantCountry(t, db, "5.160.1.1", "DE")
			wantCountry(t, db, "5.160.7.1", "TR")
			wantCountry(t, db, "5.160.7.9", "FR")
			wantCountry(t, db, "10.1.1.1", "IR")
			wantCountry(t, db, "2a01:4f8:1::5", "IR")
			db.SetOverrides(nil)
			wantCountry(t, db, "10.1.1.1", "")
		})
	}
}

func TestMissingOrBrokenFileStillAnswers(t *testing.T) {
	t.Parallel()
	db := open(t, nil)
	wantCountry(t, db, "5.160.0.1", "")
	if i := db.Info(); i.Loaded || i.LastError != "" {
		t.Errorf("missing file: %+v", i)
	}
	db = open(t, []byte("not a database"))
	wantCountry(t, db, "5.160.0.1", "")
	if i := db.Info(); i.Loaded || i.LastError == "" {
		t.Errorf("broken file: %+v", i)
	}
}

func TestUpdateInstallsAndPersists(t *testing.T) {
	t.Parallel()
	plain := build(t, mmdbwriter.Options{}, nil)
	for name, body := range map[string][]byte{"plain": plain, "gzip": zipped(t, plain)} {
		t.Run(name, func(t *testing.T) {
			db := open(t, build(t, mmdbwriter.Options{}, map[string]mmdbtype.Map{"5.160.0.0/16": country("US")}))
			wantCountry(t, db, "5.160.0.1", "US")
			db.SetSource(serveBytes(t, body), false)
			if err := db.Update(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantCountry(t, db, "5.160.0.1", "IR")
			if i := db.Info(); !i.Loaded || i.Type != "DBIP-Country-Lite" || i.BuiltAt != today.Unix() || i.CheckedAt != today.Unix() || i.LastError != "" {
				t.Errorf("info: %+v", i)
			}
			wantCountry(t, Open(db.path, quiet), "5.160.0.1", "IR")
			if _, err := os.Stat(db.path + ".tmp"); err == nil {
				t.Error("temporary file left behind")
			}
		})
	}
}

func TestLastMonthIsUsedUntilTheNewDatabaseIsOut(t *testing.T) {
	t.Parallel()
	var asked []string
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path != "/geo-2027-02.mmdb" {
			http.NotFound(w, r)
			return
		}
		w.Write(build(t, mmdbwriter.Options{}, nil))
	})
	db := open(t, nil)
	db.SetSource(base+"/geo-{YYYY-MM}.mmdb", false)
	if err := db.Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The 31st: going back a month must not skip February.
	if want := []string{"/geo-2027-03.mmdb", "/geo-2027-02.mmdb"}; !slices.Equal(asked, want) {
		t.Errorf("asked for %v, want %v", asked, want)
	}

	asked = nil
	db.SetSource(base+"/fixed.mmdb", false)
	if err := db.Update(t.Context()); err == nil || len(asked) != 1 {
		t.Errorf("fixed URL: err %v after %v", err, asked)
	}
}

func TestBadDownloadNeverReplacesAGoodDatabase(t *testing.T) {
	t.Parallel()
	good := build(t, mmdbwriter.Options{}, nil)
	asn := build(t, mmdbwriter.Options{DatabaseType: "ASN"}, map[string]mmdbtype.Map{
		"5.160.0.0/16": {"autonomous_system_number": mmdbtype.Uint32(42337)},
	})
	tar := slices.Concat(make([]byte, 257), []byte("ustar"), make([]byte, 250), good)
	big := zipped(t, make([]byte, 1<<20))
	for name, h := range map[string]http.HandlerFunc{
		"error page":       func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>blocked</html>") },
		"server error":     func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadGateway) },
		"no countries":     func(w http.ResponseWriter, _ *http.Request) { w.Write(asn) },
		"archive":          func(w http.ResponseWriter, _ *http.Request) { w.Write(tar) },
		"cut-off gzip":     func(w http.ResponseWriter, _ *http.Request) { b := zipped(t, good); w.Write(b[:len(b)-20]) },
		"compressed bomb":  func(w http.ResponseWriter, _ *http.Request) { w.Write(big) },
		"endless download": func(w http.ResponseWriter, _ *http.Request) { w.Write(make([]byte, 600<<10)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := open(t, good)
			db.maxDownload, db.maxSize = 500<<10, 700<<10
			db.SetSource(serve(t, h), false)
			if err := db.Update(t.Context()); err == nil {
				t.Fatal("accepted")
			}
			wantCountry(t, db, "5.160.0.1", "IR")
			if i := db.Info(); !i.Loaded || i.LastError == "" {
				t.Errorf("info: %+v", i)
			}
			if onDisk, err := os.ReadFile(db.path); err != nil || !bytes.Equal(onDisk, good) {
				t.Errorf("file on disk changed (%v)", err)
			}
		})
	}
}

func TestErrorsDoNotRevealTheLicenceKey(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	db := open(t, nil)
	db.SetSource(srv.URL+"/?license_key=SECRET", false)
	err := db.Update(t.Context())
	if err == nil || strings.Contains(err.Error()+db.Info().LastError, "SECRET") {
		t.Errorf("err: %v", err)
	}
}

func TestConcurrentUpdatesShareOneDownload(t *testing.T) {
	t.Parallel()
	body := build(t, mmdbwriter.Options{}, nil)
	var hits atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	db := open(t, nil)
	db.SetSource(serve(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		close(started) // panics on a second download
		<-release
		w.Write(body)
	}), false)

	impatient, giveUp := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- db.Update(impatient) }()
	<-started
	giveUp()
	if err := <-first; err != context.Canceled {
		t.Errorf("first caller: %v", err)
	}

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := db.Update(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond) // let them join
	close(release)
	wg.Wait()
	if hits.Load() != 1 {
		t.Errorf("%d downloads", hits.Load())
	}
	wantCountry(t, db, "5.160.0.1", "IR")
}

func TestRunFetchesOnlyWhenNeeded(t *testing.T) {
	t.Parallel()
	fresh := build(t, mmdbwriter.Options{}, nil)
	stale := build(t, mmdbwriter.Options{BuildEpoch: today.Add(-36 * 24 * time.Hour).Unix()}, nil)
	for name, c := range map[string]struct {
		existing []byte
		auto     bool
		want     bool
	}{
		"no database":        {nil, true, true},
		"old database":       {stale, true, true},
		"recent database":    {fresh, true, false},
		"automatic is off":   {nil, false, false},
		"off, even when old": {stale, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			db := open(t, c.existing)
			db.SetSource(serve(t, func(w http.ResponseWriter, _ *http.Request) {
				// The first tries fail, so this also covers retrying.
				if hits.Add(1) < 3 {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				w.Write(fresh)
			}), c.auto)
			ctx, cancel := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			go func() { db.Run(ctx); close(stopped) }()

			deadline := time.Now().Add(5 * time.Second)
			for c.want && time.Now().Before(deadline) && db.Info().BuiltAt != today.Unix() {
				time.Sleep(time.Millisecond)
			}
			if !c.want {
				time.Sleep(30 * time.Millisecond)
			}
			cancel()
			<-stopped
			if got := hits.Load(); (c.want && got != 3) || (!c.want && got != 0) {
				t.Errorf("%d requests", got)
			}
		})
	}
}

func TestTurningAutomaticUpdatesOnTakesEffectAtOnce(t *testing.T) {
	t.Parallel()
	db := open(t, nil)
	url := serveBytes(t, build(t, mmdbwriter.Options{}, nil))
	db.SetSource(url, false)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { db.Run(ctx); close(stopped) }()
	time.Sleep(10 * time.Millisecond)
	db.SetSource(url, true)
	for deadline := time.Now().Add(5 * time.Second); !db.Info().Loaded; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never downloaded")
		}
	}
	cancel()
	<-stopped
}
