package cache

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gozar/internal/ports"
)

var _ ports.Cache = (*Cache)(nil)

// front is a minimal proxy with a cache, the way the edge uses it.
type front struct {
	t      *testing.T
	c      *Cache
	origin *httptest.Server
	hits   atomic.Int64
	site   Site

	mu  sync.Mutex
	now time.Time
}

func newFront(t *testing.T, h http.HandlerFunc) *front {
	t.Helper()
	c, err := New(t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f := &front{t: t, c: c, site: Site{Domain: 1, Scheme: "http", Host: "example.com"}, now: time.Now()}
	c.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	c.SetMax(16 << 20)
	f.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(f.origin.Close)
	return f
}

func (f *front) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// do sends a request through the front. header is a list of names and values.
func (f *front) do(method, target string, header ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Add(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	if err := f.serve(w, r); err != nil {
		f.t.Fatalf("%s %s: %v", method, target, err)
	}
	return w
}

func (f *front) serve(w http.ResponseWriter, r *http.Request) error {
	hit, fill := f.c.Lookup(f.site, r)
	if hit != nil {
		w.Header().Set("X-Cache", "HIT")
		return hit.Serve(w, r)
	}
	if fill != nil {
		defer fill.Close()
	}
	out, _ := http.NewRequest(r.Method, f.origin.URL+r.URL.RequestURI(), nil)
	out.Header = r.Header.Clone()
	res, err := (&http.Transport{DisableCompression: true, DisableKeepAlives: true}).RoundTrip(out)
	if err != nil {
		return err
	}
	defer func() { res.Body.Close() }()
	state := "BYPASS"
	if fill != nil && fill.Store(res) {
		state = "MISS"
	}
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.Header().Set("X-Cache", state)
	w.WriteHeader(res.StatusCode)
	_, err = io.Copy(w, res.Body)
	return err
}

func (f *front) want(state string, w *httptest.ResponseRecorder) {
	f.t.Helper()
	if got := w.Header().Get("X-Cache"); got != state {
		f.t.Errorf("X-Cache = %q, want %q", got, state)
	}
}

func TestWhatIsStored(t *testing.T) {
	t.Parallel()
	const page, css = "text/html; charset=utf-8", "text/css"
	type h = map[string]string
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	for _, c := range []struct {
		name   string
		path   string
		status int
		res    h
		req    []string
		want   string // what a second, identical request gets
	}{
		{"static file", "/a.css", 200, h{"Content-Type": css}, nil, "HIT"},
		{"static file with cookies", "/a.css", 200, h{"Content-Type": css}, []string{"Cookie", "s=1"}, "HIT"},
		{"document", "/a.pdf", 200, h{"Content-Type": "application/pdf"}, nil, "HIT"},
		{"document of a logged-in user", "/invoices/42.pdf", 200, h{"Content-Type": "application/pdf"}, []string{"Cookie", "s=1"}, "BYPASS"},
		{"public document, cookies", "/a.pdf", 200, h{"Content-Type": "application/pdf", "Cache-Control": "public"}, []string{"Cookie", "s=1"}, "HIT"},
		{"upper-case extension", "/A.JPG", 200, h{"Content-Type": "image/jpeg"}, nil, "HIT"},
		{"page without freshness", "/", 200, h{"Content-Type": page}, nil, "BYPASS"},
		{"page with max-age", "/", 200, h{"Content-Type": page, "Cache-Control": "max-age=60"}, nil, "HIT"},
		{"page with max-age, cookies", "/", 200, h{"Content-Type": page, "Cache-Control": "max-age=60"}, []string{"Cookie", "s=1"}, "BYPASS"},
		{"public page, cookies", "/", 200, h{"Content-Type": page, "Cache-Control": "Public, Max-Age=60"}, []string{"Cookie", "s=1"}, "HIT"},
		{"cache deception", "/account/x.css", 200, h{"Content-Type": page}, []string{"Cookie", "s=1"}, "BYPASS"},
		{"cache deception with max-age", "/account/x.css", 200, h{"Content-Type": page, "Cache-Control": "max-age=60"}, []string{"Cookie", "s=1"}, "BYPASS"},
		{"static path without a type", "/a.css", 200, h{"Content-Type": ""}, nil, "BYPASS"},
		{"s-maxage wins", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "max-age=60, s-maxage=0"}, nil, "BYPASS"},
		{"max-age=0", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "max-age=0"}, nil, "BYPASS"},
		{"nonsense max-age", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "max-age=soon"}, nil, "BYPASS"},
		{"older than max-age", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "max-age=60", "Age": "60"}, nil, "BYPASS"},
		{"private", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "private, max-age=60"}, nil, "BYPASS"},
		{"private fields", "/a.css", 200, h{"Content-Type": css, "Cache-Control": `max-age=60, private="x"`}, nil, "BYPASS"},
		{"no-store", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "no-store"}, nil, "BYPASS"},
		{"no-cache", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "no-cache"}, nil, "BYPASS"},
		{"pragma", "/a.css", 200, h{"Content-Type": css, "Pragma": "no-cache"}, nil, "BYPASS"},
		{"expires later", "/", 200, h{"Content-Type": page, "Expires": future}, nil, "HIT"},
		{"expired", "/a.css", 200, h{"Content-Type": css, "Expires": past}, nil, "BYPASS"},
		{"expires 0", "/a.css", 200, h{"Content-Type": css, "Expires": "0"}, nil, "BYPASS"},
		{"sets a cookie", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "public, max-age=60", "Set-Cookie": "s=1"}, nil, "BYPASS"},
		{"varies by encoding", "/a.css", 200, h{"Content-Type": css, "Vary": "accept-encoding"}, nil, "HIT"},
		{"varies by cookie", "/a.css", 200, h{"Content-Type": css, "Vary": "Accept-Encoding, Cookie"}, nil, "BYPASS"},
		{"varies by anything", "/a.css", 200, h{"Content-Type": css, "Vary": "*"}, nil, "BYPASS"},
		{"echoed origin", "/a.woff2", 200, h{"Content-Type": "font/woff2", "Access-Control-Allow-Origin": "https://a.com"}, nil, "BYPASS"},
		{"encoding nobody asked for", "/a.css", 200, h{"Content-Type": css, "Content-Encoding": "br"}, []string{"Accept-Encoding", "gzip"}, "BYPASS"},
		{"encoding asked for", "/a.css", 200, h{"Content-Type": css, "Content-Encoding": "br"}, []string{"Accept-Encoding", "gzip, br"}, "HIT"},
		{"redirect without freshness", "/a.css", 301, h{"Content-Type": css, "Location": "/b"}, nil, "BYPASS"},
		{"redirect with freshness", "/old", 301, h{"Location": "/b", "Cache-Control": "max-age=60"}, nil, "HIT"},
		{"missing file", "/a.css", 404, h{"Content-Type": css}, nil, "BYPASS"},
		{"missing with freshness", "/a.css", 404, h{"Content-Type": css, "Cache-Control": "max-age=60"}, nil, "HIT"},
		{"temporary redirect", "/a.css", 302, h{"Location": "/b", "Cache-Control": "max-age=60"}, nil, "BYPASS"},
		{"server error", "/a.css", 500, h{"Content-Type": css, "Cache-Control": "max-age=60"}, nil, "BYPASS"},
		{"authorization", "/a.css", 200, h{"Content-Type": css, "Cache-Control": "public, max-age=60"}, []string{"Authorization", "Basic x"}, "BYPASS"},
		{"client no-store", "/a.css", 200, h{"Content-Type": css}, []string{"Cache-Control", "no-store"}, "BYPASS"},
		{"method override", "/a.css", 200, h{"Content-Type": css}, []string{"X-HTTP-Method-Override", "DELETE"}, "BYPASS"},
		{"very long URL", "/a.css?" + strings.Repeat("x", maxURL), 200, h{"Content-Type": css}, nil, "BYPASS"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFront(t, func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range c.res {
					w.Header().Set(k, v)
				}
				w.WriteHeader(c.status)
				io.WriteString(w, "body")
			})
			first := f.do("GET", c.path, c.req...)
			second := f.do("GET", c.path, c.req...)
			f.want(c.want, second)
			if first.Code != c.status || second.Code != c.status || second.Body.String() != "body" {
				t.Errorf("answers: %d, then %d %q", first.Code, second.Code, second.Body)
			}
			for k, v := range c.res {
				if k != "Age" && second.Header().Get(k) != v {
					t.Errorf("%s = %q, want %q", k, second.Header().Get(k), v)
				}
			}
		})
	}
}

func TestVisitorsWithCookiesNeverShareAPrivateLookingPage(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "for "+r.Header.Get("Cookie"))
	})
	f.do("GET", "/") // stored for visitors without cookies
	f.want("HIT", f.do("GET", "/"))
	if w := f.do("GET", "/", "Cookie", "u=1"); w.Body.String() != "for u=1" {
		t.Errorf("a logged-in visitor got %q", w.Body)
	}
	if w := f.do("GET", "/"); w.Body.String() != "for " {
		t.Errorf("an anonymous visitor got %q", w.Body)
	}
}

func TestKeysSeparateWhatDiffers(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, r.URL.RequestURI())
	})
	f.do("GET", "/a.css?v=1", "Accept-Encoding", "gzip, deflate, br;q=0.5")
	f.want("HIT", f.do("GET", "/a.css?v=1", "Accept-Encoding", "br,gzip"))
	f.want("MISS", f.do("GET", "/a.css?v=1", "Accept-Encoding", "gzip, br;q=0"))
	f.want("MISS", f.do("GET", "/a.css?v=1"))
	f.want("MISS", f.do("GET", "/a.css?v=2"))
	f.want("MISS", f.do("GET", "/%61.css?v=1"))
	for _, other := range []Site{{1, "https", "example.com", 0}, {1, "http", "www.example.com", 0}, {2, "http", "example.com", 0}} {
		f.site = other
		f.want("MISS", f.do("GET", "/a.css?v=1"))
	}
}

func TestObjectsExpire(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		if r.URL.Path == "/own.css" {
			w.Header().Set("Cache-Control", "max-age=100")
			w.Header().Set("Age", "40")
		}
	})
	f.site.TTL = time.Hour
	f.do("GET", "/own.css")
	f.do("GET", "/ttl.css")
	f.advance(59 * time.Second)
	own := f.do("GET", "/own.css")
	f.want("HIT", own)
	if age, _ := strconv.Atoi(own.Header().Get("Age")); age < 98 || age > 100 {
		t.Errorf("Age = %d, want 99", age)
	}
	f.advance(2 * time.Second)
	f.want("MISS", f.do("GET", "/own.css"))
	f.want("HIT", f.do("GET", "/ttl.css"))
	f.advance(time.Hour)
	f.want("MISS", f.do("GET", "/ttl.css"))
}

func TestStoredObjectsAnswerRangesConditionsAndHEAD(t *testing.T) {
	t.Parallel()
	modified := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC).Format(http.TimeFormat)
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(206)
			io.WriteString(w, "partial")
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", modified)
		io.WriteString(w, "0123456789")
	})
	f.want("BYPASS", f.do("GET", "/a.png", "Range", "bytes=0-1"))
	f.want("BYPASS", f.do("HEAD", "/a.png"))
	if s := f.c.Stats(); s.Entries != 0 || s.Bytes != 0 {
		t.Fatalf("stored something from a partial answer or HEAD: %+v", s)
	}
	f.want("MISS", f.do("GET", "/a.png"))
	for _, c := range []struct {
		method string
		header []string
		status int
		body   string
		length string
	}{
		{"GET", nil, 200, "0123456789", "10"},
		{"HEAD", nil, 200, "", "10"},
		{"GET", []string{"Range", "bytes=2-4"}, 206, "234", "3"},
		{"GET", []string{"Range", "bytes=-2"}, 206, "89", "2"},
		{"GET", []string{"Range", "bytes=50-"}, 416, "invalid range: failed to overlap\n", ""},
		{"GET", []string{"Range", "bytes=2-4", "If-Range", `"v0"`}, 200, "0123456789", "10"},
		{"GET", []string{"If-None-Match", `"v1"`}, 304, "", ""},
		{"GET", []string{"If-None-Match", `"v0"`}, 200, "0123456789", "10"},
		{"GET", []string{"If-Modified-Since", modified}, 304, "", ""},
	} {
		w := f.do(c.method, "/a.png", c.header...)
		f.want("HIT", w)
		if w.Code != c.status || w.Body.String() != c.body || w.Header().Get("Content-Length") != c.length {
			t.Errorf("%s %v: %d %q, Content-Length %q", c.method, c.header, w.Code, w.Body, w.Header().Get("Content-Length"))
		}
	}
	// The browser's condition is about its own copy, so it reaches the origin.
	f.want("BYPASS", f.do("GET", "/a.png", "If-Match", `"v0"`))
}

func TestIncompleteBodiesAreNotStored(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		switch r.URL.Path {
		case "/short.css": // the connection breaks
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		case "/close.css": // the end is only marked by closing
			c, _, _ := w.(http.Hijacker).Hijack()
			io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/css\r\n\r\nmaybe all")
			c.Close()
		default:
			w.Write(make([]byte, 1<<20))
		}
	})
	if err := f.serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/short.css", nil)); err == nil {
		t.Error("the broken response looked complete")
	}
	f.want("BYPASS", f.do("GET", "/close.css"))
	if err := f.serve(&leaver{}, httptest.NewRequest("GET", "/big.css", nil)); err == nil {
		t.Error("the visitor did not leave")
	}
	if s := f.c.Stats(); s.Entries != 0 || s.Bytes != 0 {
		t.Errorf("something is left: %+v", s)
	}
	if n := f.files(); n != 0 {
		t.Errorf("%d files left", n)
	}
	f.want("MISS", f.do("GET", "/big.css"))
	f.want("HIT", f.do("GET", "/big.css"))
}

// leaver is a visitor who goes away after the first piece.
type leaver struct {
	h http.Header
	n int
}

func (l *leaver) Header() http.Header {
	if l.h == nil {
		l.h = http.Header{}
	}
	return l.h
}
func (l *leaver) WriteHeader(int) {}
func (l *leaver) Write(p []byte) (int, error) {
	if l.n++; l.n > 1 {
		return 0, errors.New("gone")
	}
	return len(p), nil
}

func (f *front) files() int {
	files, err := os.ReadDir(f.c.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(files)
}

func TestPurge(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", "text/css") })
	fill := func() {
		for _, p := range []string{"/img/a.css", "/img/%DA%A9.css", "/other.css"} {
			f.do("GET", p)
		}
	}
	fill()
	f.site.Domain = 2
	f.do("GET", "/img/a.css")
	f.site.Domain = 1

	for _, c := range []struct {
		path string
		want int
	}{{"/img/ک", 1}, {"/img/%DA%A9", 0}, {"img/", 1}, {"/nothing", 0}, {"", 1}, {"", 0}} {
		if n := f.c.Purge(1, c.path); n != c.want {
			t.Errorf("Purge(%q) = %d, want %d", c.path, n, c.want)
		}
	}
	f.want("MISS", f.do("GET", "/other.css"))
	f.site.Domain = 2
	f.want("HIT", f.do("GET", "/img/a.css"))
}

func TestPurgeAlsoStopsResponsesStillArriving(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}), make(chan struct{})
	var slow atomic.Bool
	slow.Store(true)
	f := newFront(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		if slow.Load() {
			io.WriteString(w, "old")
			w.(http.Flusher).Flush()
			reached <- struct{}{}
			<-release
		}
		io.WriteString(w, "new")
	})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- f.do("GET", "/a.css") }()
	<-reached
	slow.Store(false)
	f.c.Purge(1, "")
	// The next visitor stores the new version while the old one still runs.
	f.want("MISS", f.do("GET", "/a.css"))
	close(release)
	if w := <-done; w.Body.String() != "oldnew" {
		t.Errorf("the purge disturbed a visitor: %q", w.Body)
	}
	if w := f.do("GET", "/a.css"); w.Header().Get("X-Cache") != "HIT" || w.Body.String() != "new" {
		t.Errorf("after the purge: %s %q", w.Header().Get("X-Cache"), w.Body)
	}
	if s := f.c.Stats(); s.Entries != 1 || f.files() != 1 {
		t.Errorf("%+v, %d files; want one of each", s, f.files())
	}
}

func TestASlowFirstVisitorDoesNotHoldUpOthers(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}, 1), make(chan struct{})
	var n atomic.Int64
	f := newFront(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		if n.Add(1) == 1 {
			reached <- struct{}{}
			<-release
		}
		io.WriteString(w, "x")
	})
	done := make(chan struct{})
	go func() { defer close(done); f.do("GET", "/a.css") }()
	<-reached
	f.want("MISS", f.do("GET", "/a.css"))
	close(release)
	<-done
	f.want("HIT", f.do("GET", "/a.css"))
}

func TestSizeIsBoundedAndTheOldestGoFirst(t *testing.T) {
	t.Parallel()
	const size = 100 << 10
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		n := size
		if r.URL.Path == "/huge.css" {
			n = 300 << 10
		}
		w.Write(make([]byte, n))
	})
	f.c.SetMax(1 << 20) // 10 objects of 100 KiB, none above 128 KiB
	f.do("GET", "/keep.css")
	for i := range 30 {
		f.do("GET", "/"+strconv.Itoa(i)+".css")
		f.want("HIT", f.do("GET", "/keep.css"))
		if s := f.c.Stats(); s.Bytes > s.MaxByte {
			t.Fatalf("%d bytes stored, limit %d", s.Bytes, s.MaxByte)
		}
	}
	f.want("MISS", f.do("GET", "/0.css"))
	f.do("GET", "/huge.css")
	if w := f.do("GET", "/huge.css"); w.Header().Get("X-Cache") == "HIT" || w.Body.Len() != 300<<10 {
		t.Errorf("an object above the size limit: %s, %d bytes", w.Header().Get("X-Cache"), w.Body.Len())
	}
	if s := f.c.Stats(); int64(f.files()) != s.Entries {
		t.Errorf("%d files for %d objects", f.files(), s.Entries)
	}
	f.c.SetMax(0)
	if s := f.c.Stats(); s.Entries != 0 || s.Bytes != 0 || f.files() != 0 {
		t.Errorf("after switching off: %+v, %d files", s, f.files())
	}
	f.want("BYPASS", f.do("GET", "/0.css"))
}

func TestEvictionDuringAHitDoesNotBreakIt(t *testing.T) {
	t.Parallel()
	body := bytes.Repeat([]byte("0123456789"), 1000)
	f := newFront(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write(body)
	})
	f.do("GET", "/a.css")
	r := httptest.NewRequest("GET", "/a.css", nil)
	hit, _ := f.c.Lookup(f.site, r)
	if hit == nil {
		t.Fatal("no hit")
	}
	f.c.Purge(1, "")
	if s := f.c.Stats(); s.Entries != 0 || s.Bytes == 0 {
		t.Errorf("a file still being read must count as used: %+v", s)
	}
	w := httptest.NewRecorder()
	if err := hit.Serve(w, r); err != nil || !bytes.Equal(w.Body.Bytes(), body) {
		t.Errorf("hit: %v, %d bytes", err, w.Body.Len())
	}
	if s := f.c.Stats(); s.Bytes != 0 || f.files() != 0 {
		t.Errorf("the file was not deleted afterwards: %+v, %d files", s, f.files())
	}
}

func TestLostFilesAreAMiss(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", "text/css") })
	f.do("GET", "/a.css")
	files, _ := filepath.Glob(filepath.Join(f.c.dir, "*"))
	for _, name := range files {
		os.Truncate(name, 3)
	}
	f.want("MISS", f.do("GET", "/a.css"))
	f.want("HIT", f.do("GET", "/a.css"))
	if s := f.c.Stats(); s.Entries != 1 || f.files() != 1 {
		t.Errorf("%+v, %d files", s, f.files())
	}
}

func TestRestartStartsEmptyAndLeavesOtherFilesAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	c, err := New(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(c.dir, "1")
	other := filepath.Join(dir, "notes.txt")
	for _, name := range []string{old, other} {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c, err = New(dir, log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old object is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("deleted a file that is not ours: %v", err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if left, _ := filepath.Glob(filepath.Join(dir, "old-*")); len(left) == 0 {
			break
		} else if time.Now().After(end) {
			t.Fatalf("left behind: %v", left)
		}
	}
	_ = c
}

func TestConcurrentUseKeepsTheBooksStraight(t *testing.T) {
	t.Parallel()
	f := newFront(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		io.WriteString(w, strings.Repeat(r.URL.Path, 2000))
	})
	f.c.SetMax(300 << 10)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 60 {
				path := "/" + strconv.Itoa((g+i)%25) + ".css"
				w := httptest.NewRecorder()
				if err := f.serve(w, httptest.NewRequest("GET", path, nil)); err != nil || w.Body.String() != strings.Repeat(path, 2000) {
					t.Errorf("%s: %v, wrong body of %d bytes", path, err, w.Body.Len())
				}
				if i%20 == g {
					f.c.Purge(1, "/1")
				}
			}
		})
	}
	wg.Wait()
	s := f.c.Stats()
	if s.Bytes > s.MaxByte || int64(f.files()) != s.Entries {
		t.Errorf("%+v with %d files", s, f.files())
	}
	f.c.Purge(1, "")
	if s := f.c.Stats(); s.Bytes != 0 || s.Entries != 0 || f.files() != 0 {
		t.Errorf("after purging everything: %+v, %d files", s, f.files())
	}
}
