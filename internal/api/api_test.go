package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"gozar/internal/model"
	"gozar/internal/testkit"
)

const password = "correct horse battery"

var passwordHash = sync.OnceValue(func() string {
	h, err := HashPassword(password)
	if err != nil {
		panic(err)
	}
	return h
})

type fakeCerts struct {
	state   string
	retried []int64
}

func (f *fakeCerts) Status(d *model.Domain, hosts []string) []model.CertStatus {
	if f.state == "" {
		return nil
	}
	return []model.CertStatus{{Host: hosts[0], State: f.state}}
}
func (f *fakeCerts) Sync(context.Context) error { return nil }
func (f *fakeCerts) Retry(_ context.Context, id int64) error {
	f.retried = append(f.retried, id)
	return nil
}

type fakeChecker struct {
	status  model.DNSStatus
	checked []int64
	hook    func()
}

func (f *fakeChecker) DNSStatus(int64) model.DNSStatus { return f.status }
func (f *fakeChecker) CheckNow(_ context.Context, id int64) (model.DNSStatus, error) {
	f.checked = append(f.checked, id)
	if f.hook != nil {
		f.hook()
	}
	return f.status, nil
}

type fakeGeo struct{ err error }

func (f *fakeGeo) Info() model.GeoInfo          { return model.GeoInfo{Loaded: f.err == nil, Type: "country"} }
func (f *fakeGeo) Update(context.Context) error { return f.err }

type fakeCache struct{ purged []string }

func (f *fakeCache) Purge(_ int64, path string) int {
	f.purged = append(f.purged, path)
	return 3
}
func (f *fakeCache) Stats() model.CacheStats { return model.CacheStats{Entries: 1} }

type fakeNotifier struct {
	err  error
	sent []model.Alert
}

func (f *fakeNotifier) Send(_ context.Context, a model.Alert) error {
	f.sent = append(f.sent, a)
	return f.err
}

type fixture struct {
	*testkit.Kit
	s        *server
	h        http.Handler
	clock    time.Time
	cookie   string // sent with every request
	remote   string
	certs    *fakeCerts
	checker  *fakeChecker
	geo      *fakeGeo
	cache    *fakeCache
	notifier *fakeNotifier
	log      *bytes.Buffer
}

// setup returns a panel with the admin "root" already logged in.
func setup(t *testing.T, edit func(*model.Settings)) *fixture {
	t.Helper()
	f := fresh(t, edit)
	if err := f.Store.SetAdmin(t.Context(), "root", passwordHash()); err != nil {
		t.Fatal(err)
	}
	f.cookie = f.newSession("token-of-root")
	return f
}

// fresh returns a panel nobody has set up yet.
func fresh(t *testing.T, edit func(*model.Settings)) *fixture {
	t.Helper()
	f := &fixture{Kit: testkit.New(t, edit), clock: time.Now(), remote: "192.0.2.10:5555",
		certs: &fakeCerts{}, checker: &fakeChecker{}, geo: &fakeGeo{}, cache: &fakeCache{}, notifier: &fakeNotifier{}, log: &bytes.Buffer{}}
	f.s = newServer(Options{
		Engine: f.Engine, Certs: f.certs, Checker: f.checker, Geo: f.geo, Cache: f.cache, Notifier: f.notifier,
		ParseCert: func(cert, key string, hosts []string, _ time.Time) (int64, string) {
			if cert == "good" && key == "key" && len(hosts) > 0 {
				return 2_000_000_000, ""
			}
			return 0, cert // the reason to fail with
		},
		Static: fstest.MapFS{
			"index.html":  {Data: []byte("<!doctype html>" + strings.Repeat("panel ", 100))},
			"share.html":  {Data: []byte("<!doctype html>share")},
			"js/app.js":   {Data: []byte(strings.Repeat("export {};\n", 100))},
			"img/dot.png": {Data: []byte("\x89PNG")},
		},
		Listeners: func() []Listener { return []Listener{{Name: "panel", Addr: ":8443", OK: true}} },
		DBPath:    filepath.Join(t.TempDir(), "gozar.db"),
		Version:   "1.2.3", StartedAt: time.Now(), Log: slog.New(slog.NewTextHandler(f.log, nil)),
	})
	f.s.now = func() time.Time { return f.clock }
	f.h = f.s.handler()
	return f
}

func (f *fixture) newSession(token string) string {
	f.T.Helper()
	admin, err := f.Store.Admin(context.Background(), "root")
	if err != nil {
		f.T.Fatal(err)
	}
	err = f.Store.CreateSession(context.Background(), model.Session{AdminID: admin.ID, TokenHash: hashToken(token),
		CreatedAt: f.clock.Unix(), ExpiresAt: f.clock.Add(sessionLife).Unix()})
	if err != nil {
		f.T.Fatal(err)
	}
	return token
}

type reply struct {
	*httptest.ResponseRecorder
	t testing.TB
}

// do sends a request like the panel does. A string body is sent as it is.
func (f *fixture) do(method, path string, body any, edit ...func(*http.Request)) *reply {
	f.T.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			f.T.Fatal(err)
		}
		rd = bytes.NewReader(data)
	}
	r := httptest.NewRequest(method, path, rd)
	r.RemoteAddr = f.remote
	r.Header.Set("X-Gozar", "1")
	if f.cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: f.cookie})
	}
	for _, fn := range edit {
		fn(r)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return &reply{w, f.T}
}

func (r *reply) want(status int) *reply {
	r.t.Helper()
	if r.Code != status {
		r.t.Fatalf("status %d, want %d: %s", r.Code, status, r.Body)
	}
	return r
}

// fails expects an error; what is "code" or "field: reason" of a validation.
func (r *reply) fails(status int, what string) {
	r.t.Helper()
	r.want(status)
	var v struct {
		Error struct{ Code, Field, Reason string }
	}
	r.into(&v)
	got := v.Error.Code
	if got == "validation" {
		got = v.Error.Field + ": " + v.Error.Reason
	}
	if got != what {
		r.t.Fatalf("error %q, want %q", got, what)
	}
}

func (r *reply) into(v any) {
	r.t.Helper()
	if err := json.Unmarshal(r.Body.Bytes(), v); err != nil {
		r.t.Fatalf("%v in %q", err, r.Body)
	}
}

func (f *fixture) lastAudit() model.AuditEntry {
	f.T.Helper()
	list, err := f.Store.AuditLog(context.Background(), 0, 1)
	if err != nil || len(list) == 0 {
		f.T.Fatal("no audit entry", err)
	}
	return list[0]
}

func (f *fixture) privateRoutes() (list []string) {
	f.s.privateRoutes(func(p string, _ handler) { list = append(list, p) })
	return list
}

func docs(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../docs/API.md")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

var pathParam = regexp.MustCompile(`\{\w+\}`)

func TestEveryDocumentedRouteExistsAndEveryRouteIsDocumented(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	have := f.privateRoutes()
	f.s.publicRoutes(func(p string, _ handler) { have = append(have, p) })
	var documented []string
	for _, m := range regexp.MustCompile("(?m)^\\| `((?:GET|POST|PUT|DELETE) /api/[^`?]+)").FindAllStringSubmatch(docs(t), -1) {
		documented = append(documented, m[1])
	}
	slices.Sort(have)
	slices.Sort(documented)
	if !slices.Equal(have, documented) {
		t.Errorf("routes differ\n have %q\n docs %q", have, documented)
	}
}

func TestPrivateRoutesNeedALogin(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	for _, cookie := range []string{"", "forged"} {
		f.cookie = cookie
		for _, p := range append(f.privateRoutes(), "GET /api/nothing", "PATCH /api/me") {
			method, path, _ := strings.Cut(p, " ")
			f.do(method, pathParam.ReplaceAllString(path, "1"), nil).fails(401, "unauthorized")
		}
	}
	if f.Snapshot().Domain(1) == nil {
		t.Error("a request without a login changed something")
	}
}

func TestUnknownRoutesAndIDsAreNotFound(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	for _, p := range f.privateRoutes() {
		method, path, _ := strings.Cut(p, " ")
		if !strings.Contains(path, "{") || method == "PUT" || method == "POST" {
			continue
		}
		for _, id := range []string{"99", "0", "-1", "x"} {
			f.do(method, pathParam.ReplaceAllString(path, id), nil).fails(404, "not_found")
		}
	}
	f.do("PUT", "/api/domains/99", model.Domain{Name: "a.com"}).fails(404, "not_found")
	f.do("POST", "/api/domains/99/enabled", `{"enabled":true}`).fails(404, "not_found")
	f.do("POST", "/api/domains/99/reset-usage", nil).fails(404, "not_found")
	f.do("GET", "/api/nothing", nil).fails(404, "not_found")
	f.do("PATCH", "/api/me", nil).fails(404, "not_found")
}

func TestChangesNeedTheCSRFHeader(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	without := func(r *http.Request) { r.Header.Del("X-Gozar") }
	f.do("POST", "/api/domains", model.Domain{Name: "a.com"}, without).fails(403, "csrf")
	f.do("POST", "/api/login", `{}`, without).fails(403, "csrf")
	f.do("GET", "/api/me", nil, without).want(200)
}

func TestMalformedBodiesAreRefused(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.do("POST", "/api/domains", `{"name":"a.com","surprise":1}`).fails(400, "bad_json")
	f.do("POST", "/api/domains", `{"name":`).fails(400, "bad_json")
	f.do("POST", "/api/domains", `{"name":"a.com"} {}`).fails(400, "bad_json")
	f.do("POST", "/api/domains", nil).fails(400, "bad_json")
	f.do("POST", "/api/domains", `{"note":"`+strings.Repeat("x", maxBody)+`"}`).fails(400, "bad_json")
}

func TestAPanicBecomesAnInternalErrorWithoutDetails(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(nil)
	f.checker.hook = func() { panic("secret detail") }
	r := f.do("POST", "/api/domains/1/check", nil)
	if strings.Contains(r.Body.String(), "secret") {
		t.Error("the detail reached the client")
	}
	r.fails(500, "internal")
	if !strings.Contains(f.log.String(), "secret detail") {
		t.Error("the detail is not in the log")
	}
}

func TestSecurityHeaders(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.test.net" })
	overTLS := func(host string) func(*http.Request) {
		return func(r *http.Request) { r.Host, r.TLS = host, &tls.ConnectionState{} }
	}
	for _, path := range []string{"/", "/nothing", "/s/abc", "/healthz", "/api/me", "/api/nothing"} {
		h := f.do("GET", path, nil).Header()
		if h.Get("Content-Security-Policy") != contentSecurityPolicy || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Robots-Tag") != "noindex" {
			t.Errorf("%s: security headers are missing: %v", path, h)
		}
		if h.Get("Strict-Transport-Security") != "" {
			t.Errorf("%s: HSTS over plain HTTP", path)
		}
		if got := h.Get("Cache-Control"); strings.HasPrefix(path, "/api/") && got != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, got)
		}
	}
	for host, want := range map[string]bool{"panel.test.net:8443": true, "198.51.100.1:8443": false, "customer.com": false} {
		if got := f.do("GET", "/", nil, overTLS(host)).Header().Get("Strict-Transport-Security") != ""; got != want {
			t.Errorf("HSTS on %s = %v", host, got)
		}
	}
}

// ---- contract

// keysOf lists the paths of all keys in v, down to where shape has none.
func keysOf(prefix string, v, shape any, out map[string]bool) {
	if list, ok := shape.([]any); ok {
		if items, ok := v.([]any); ok && len(list) > 0 && len(items) > 0 {
			keysOf(prefix+"[]", items[0], list[0], out)
		}
		return
	}
	m, _ := v.(map[string]any)
	s, _ := shape.(map[string]any)
	if len(s) == 0 {
		return // the sample leaves it open
	}
	for k, x := range m {
		out[prefix+"."+k] = true
		keysOf(prefix+"."+k, x, s[k], out)
	}
}

func sameShape(t *testing.T, name string, got, sample any) {
	t.Helper()
	have, want := map[string]bool{}, map[string]bool{}
	keysOf("", got, sample, have)
	keysOf("", sample, sample, want)
	if len(want) == 0 {
		t.Fatalf("%s: the sample has no keys", name)
	}
	if !maps.Equal(have, want) {
		t.Errorf("%s differs from docs/API.md\n have %v\n docs %v", name, slices.Sorted(maps.Keys(have)), slices.Sorted(maps.Keys(want)))
	}
}

// sample reads a ```jsonc block of the document that starts with "// name".
func sample(t *testing.T, doc, name string) (v any) {
	t.Helper()
	_, block, ok := strings.Cut(doc, "```jsonc\n// "+name)
	if !ok {
		t.Fatalf("no sample of %s", name)
	}
	_, block, _ = strings.Cut(block, "\n")
	block, _, _ = strings.Cut(block, "```")
	block = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`).ReplaceAllString(block, "")
	if err := json.Unmarshal([]byte(block), &v); err != nil {
		t.Fatalf("sample of %s: %v\n%s", name, err, block)
	}
	return v
}

// shorthand reads a shape written like `{a, b: {c: bool}}` that follows marker.
func shorthand(t *testing.T, doc, marker string) (v any) {
	t.Helper()
	_, rest, ok := strings.Cut(doc, marker)
	if !ok {
		t.Fatalf("no %q in the document", marker)
	}
	text := rest[strings.Index(rest, "{"):]
	text = text[:strings.Index(text, "`")]
	text = regexp.MustCompile(`: (bool|\[string\])`).ReplaceAllString(text, ": 0")
	text = strings.ReplaceAll(text, `"<id>"`, "ID")
	text = regexp.MustCompile(`[A-Za-z]\w*:?`).ReplaceAllStringFunc(text, func(k string) string {
		if key, ok := strings.CutSuffix(k, ":"); ok {
			return `"` + key + `":`
		}
		return `"` + k + `": 0`
	})
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("shape after %q: %v\n%s", marker, err, text)
	}
	return v
}

func TestResponsesHaveTheDocumentedKeys(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	doc := docs(t)
	f.certs.state = "valid"
	ds := f.Add(func(d *model.Domain) { d.Mode, d.ShareToken = model.ModeNS, "tok" })
	get := func(path string) (v any) {
		f.do("GET", path, nil).want(200).into(&v)
		return v
	}
	asJSON := func(x any) (v any) {
		data, _ := json.Marshal(x)
		json.Unmarshal(data, &v)
		return v
	}

	view := get("/api/domains/1")
	sameShape(t, "DomainView", view, sample(t, doc, "DomainView"))
	sameShape(t, "Domain", view.(map[string]any)["domain"], asJSON(ds.Domain))
	sameShape(t, "Stats", get("/api/domains/1/stats?range=7d"), sample(t, doc, "Stats"))
	sameShape(t, "System", get("/api/system"), sample(t, doc, "System"))
	sameShape(t, "Settings", get("/api/settings"), asJSON(model.DefaultSettings()))
	sameShape(t, "Me", get("/api/me"), shorthand(t, doc, "`Me` ="))
	sameShape(t, "simulate", get("/api/domains/1/simulate?ip=5.160.0.1"), shorthand(t, doc, "simulate?ip=1.2.3.4"))
	sameShape(t, "share", get("/api/public/share/tok"), shorthand(t, doc, "/api/public/share/"+"{token}` | "))
	sameShape(t, "counts", get("/api/overview").(map[string]any)["counts"], shorthand(t, doc, "`counts:"))

	overview := sample(t, doc, "Stats").(map[string]any)
	overview["top"], overview["counts"] = nil, nil
	sameShape(t, "overview", get("/api/overview?range=30d"), overview)

	report := get("/api/report?from=2026-06-01&to=2026-06-02").(map[string]any)
	row := shorthand(t, doc, "`ReportRow` =").(map[string]any)
	row["totals"] = asJSON(model.HourPoint{})
	sameShape(t, "ReportRow", report["domains"].([]any)[0], row)
	delete(report, "domains")
	sameShape(t, "report", report, sample(t, doc, "Stats"))

	var check any
	f.do("POST", "/api/settings/check", nil).want(200).into(&check)
	want := shorthand(t, doc, "`POST /api/settings/check` | ").(map[string]any)
	want["dns"], want["panel_cert"] = asJSON(model.DNSStatus{}), nil
	sameShape(t, "check", check, want)

	live := get("/api/live").(map[string]any)
	rate := shorthand(t, doc, "`GET /api/live`").(map[string]any)["domains"].(map[string]any)["ID"]
	sameShape(t, "live", live["domains"].(map[string]any)["1"], rate)

	for _, path := range []string{"/api/domains", "/api/domains/1/requests", "/api/domains/1/records", "/api/audit", "/api/sessions", "/api/live"} {
		if body := f.do("GET", path, nil).want(200).Body.String(); strings.Contains(body, "null") {
			t.Errorf("%s has a null list: %s", path, body)
		}
	}
}

// ---- changes

func TestAChangeIsFinishedWhenTheBrowserLeaves(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	gone, cancel := context.WithCancel(t.Context())
	c := &call{w: httptest.NewRecorder(), r: httptest.NewRequest("PUT", "/", nil).WithContext(gone)}
	err := f.s.change(c, func(ctx context.Context) (entry, error) {
		set := f.Snapshot().Settings
		set.BrandName = "New"
		err := f.Store.SaveSettings(ctx, set)
		cancel()
		return entry{action: "settings.update"}, err
	})
	if err != nil || f.Snapshot().Settings.BrandName != "New" {
		t.Errorf("err %v, brand %q", err, f.Snapshot().Settings.BrandName)
	}
}

func TestAStoredChangeThatCannotGoLiveIsReported(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	c := &call{w: httptest.NewRecorder(), r: httptest.NewRequest("PUT", "/", nil)}
	err := f.s.change(c, func(context.Context) (entry, error) {
		return entry{action: "x"}, f.Store.Close() // stands in for a disk that fails right after the write
	})
	if err == nil {
		t.Fatal("no error")
	}
	f.s.fail(c, err)
	(&reply{c.w.(*httptest.ResponseRecorder), t}).fails(500, "internal")
	if !strings.Contains(f.log.String(), "not active") {
		t.Error("not logged:", f.log)
	}
}
