// Package api serves the admin panel: its static files and the JSON API
// described in docs/API.md.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/ports"
	"gozar/internal/store"
)

const (
	maxBody        = 1 << 20
	bodyTimeout    = 30 * time.Second // to receive a request body
	writeTimeout   = 30 * time.Second // to send a response, or a piece of a download
	requestTimeout = 2 * time.Minute  // for everything a request does; a GeoIP update takes up to 60 s
	changeTimeout  = 30 * time.Second // to store a change once it has begun
)

// Listener is one address the server listens on, or failed to.
type Listener struct {
	Name  string `json:"name"` // http | https | dns | panel
	Addr  string `json:"addr"`
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// Options are the parts of the server the panel looks at and controls.
type Options struct {
	Engine   *engine.Engine
	Certs    ports.Certs
	Checker  ports.Checker
	Geo      ports.Geo
	Cache    ports.Cache
	Notifier ports.Notifier
	// ParseCert checks an uploaded certificate for hosts. reason is "" or a
	// validation code.
	ParseCert func(certPEM, keyPEM string, hosts []string, now time.Time) (notAfter int64, reason string)
	Static    fs.FS // index.html, share.html and their assets
	Listeners func() []Listener
	DBPath    string
	Version   string
	StartedAt time.Time
	Log       *slog.Logger
}

type server struct {
	Options
	now func() time.Time

	mu       sync.Mutex   // serialises changes, see change
	sessions sync.RWMutex // see changePassword
	guard    guard
	// Slots for computing password hashes, for strangers and for clients the
	// admin has logged in from.
	hashing, hashingKnown chan struct{}
	shares                window
	backingUp             sync.Mutex
}

// New returns the handler of the panel.
func New(o Options) http.Handler { return newServer(o).handler() }

func newServer(o Options) *server {
	return &server{
		Options: o,
		now:     o.Engine.Now,
		guard:   guard{ips: map[string]strikes{}, users: map[string]strikes{}},
		hashing: make(chan struct{}, maxHashing), hashingKnown: make(chan struct{}, 1),
		shares: window{n: map[string]int{}},
	}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	s.publicRoutes(func(pattern string, h handler) { mux.Handle(pattern, s.serve(h)) })
	s.privateRoutes(func(pattern string, h handler) { mux.Handle(pattern, s.serve(s.authenticated(h))) })
	// Unknown paths and methods, behind the login like everything else.
	mux.Handle("/api/", s.serve(s.authenticated(func(*call) error { return store.ErrNotFound })))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	mux.Handle("/", newStatic(s.Static, s.Log))
	return s.harden(mux)
}

func (s *server) publicRoutes(handle func(pattern string, h handler)) {
	handle("POST /api/login", s.login)
	handle("GET /api/public/share/{token}", s.publicShare)
	handle("GET /api/setup", s.setupNeeded)
	handle("POST /api/setup", s.setUp)
	handle("POST /api/setup/code", s.checkSetupCode)
}

func (s *server) privateRoutes(handle func(pattern string, h handler)) {
	handle("POST /api/logout", s.logout)
	handle("GET /api/me", s.me)
	handle("POST /api/password", s.changePassword)
	handle("GET /api/sessions", s.listSessions)
	handle("DELETE /api/sessions/{id}", s.deleteSession)

	handle("GET /api/domains", s.listDomains)
	handle("POST /api/domains", s.createDomain)
	handle("GET /api/domains/{id}", s.getDomain)
	handle("PUT /api/domains/{id}", s.updateDomain)
	handle("DELETE /api/domains/{id}", s.deleteDomain)
	handle("POST /api/domains/{id}/enabled", s.enableDomain)
	handle("POST /api/domains/{id}/reset-usage", s.resetUsage)
	handle("POST /api/domains/{id}/check", s.checkDomain)
	handle("POST /api/domains/{id}/purge", s.purge)
	handle("POST /api/domains/{id}/share", s.shareDomain)
	handle("PUT /api/domains/{id}/cert", s.putCert)
	handle("DELETE /api/domains/{id}/cert", s.deleteCert)
	handle("GET /api/domains/{id}/stats", s.domainStats)
	handle("GET /api/domains/{id}/requests", s.recentRequests)
	handle("GET /api/domains/{id}/simulate", s.simulate)
	handle("GET /api/domains/{id}/records", s.listRecords)
	handle("POST /api/domains/{id}/records", s.createRecord)
	handle("PUT /api/domains/{id}/records/{rid}", s.updateRecord)
	handle("DELETE /api/domains/{id}/records/{rid}", s.deleteRecord)

	handle("GET /api/overview", s.overview)
	handle("GET /api/report", s.report)
	handle("GET /api/live", s.live)

	handle("GET /api/settings", s.getSettings)
	handle("PUT /api/settings", s.putSettings)
	handle("POST /api/settings/check", s.checkServer)
	handle("POST /api/settings/test-notify", s.testNotify)
	handle("GET /api/system", s.system)
	handle("POST /api/geo/update", s.updateGeo)
	handle("GET /api/audit", s.auditLog)
	handle("GET /api/backup", s.backup)
}

const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self'; manifest-src 'self'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// harden adds the security headers to every response and survives panics.
func (s *server) harden(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex")
		// Only for the panel's own name: the same port also answers on customer
		// hostnames, and those must stay free to use plain HTTP.
		if host := s.Engine.Snapshot().Settings.PanelHost; r.TLS != nil && host != "" && hostOf(r) == host {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			s.Log.Error("panel request panicked", "method", r.Method, "route", r.Pattern, "panic", v, "stack", string(debug.Stack()))
			respondError(w, http.StatusInternalServerError, apiError{Code: "internal"})
		}()
		next.ServeHTTP(w, r)
	})
}

func hostOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return model.NormalizeHost(host)
}

// clientIP is the peer of the connection. Forwarding headers are not trusted:
// anybody can send them.
func clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap().WithZone("")
}

// clientKey identifies a client for rate limits. An IPv6 customer owns at
// least a /64, so that counts as one.
func clientKey(r *http.Request) string { return networkKey(clientIP(r)) }

func networkKey(ip netip.Addr) string {
	if ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}

// ---- requests and responses

// call is one API request being answered.
type call struct {
	w       http.ResponseWriter
	r       *http.Request
	admin   model.Admin // who is logged in, zero on public routes
	session model.Session
}

// handler answers a call, or returns the error to answer with.
type handler func(*call) error

// serve applies what all API routes have in common.
func (s *server) serve(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		// Overrides the server's own timeout, which may be too short for the slow routes.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(requestTimeout + writeTimeout))
		c := &call{w: w, r: r.WithContext(ctx)}
		var err error = errCSRF
		if r.Method == http.MethodGet || r.Header.Get("X-Gozar") == "1" {
			err = h(c)
		}
		if err != nil {
			s.fail(c, err)
		}
	})
}

func (c *call) ctx() context.Context { return c.r.Context() }

func (c *call) json(status int, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	respond(c.w, status, data)
	return nil
}

func (c *call) noContent() error {
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func respond(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data) // a client that has left is not an error
}

// decode reads the JSON body into v.
func (c *call) decode(v any) error {
	// net/http lifts the deadline once the body has been read to its end.
	_ = http.NewResponseController(c.w).SetReadDeadline(time.Now().Add(bodyTimeout))
	dec := json.NewDecoder(http.MaxBytesReader(c.w, c.r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errBadJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return errBadJSON
	}
	return nil
}

// id reads a path parameter.
func (c *call) id(name string) (int64, error) {
	id, err := strconv.ParseInt(c.r.PathValue(name), 10, 64)
	if err != nil || id < 1 {
		return 0, store.ErrNotFound
	}
	return id, nil
}

// apiError is an error response other than a validation failure.
type apiError struct {
	Code   string `json:"code"`
	Field  string `json:"field,omitempty"`
	Reason string `json:"reason,omitempty"`

	status int
	retry  time.Duration
}

func (e *apiError) Error() string { return e.Code }

var (
	errBadJSON        = &apiError{status: http.StatusBadRequest, Code: "bad_json"}
	errUnauthorized   = &apiError{status: http.StatusUnauthorized, Code: "unauthorized"}
	errBadCredentials = &apiError{status: http.StatusUnauthorized, Code: "bad_credentials"}
	errCSRF           = &apiError{status: http.StatusForbidden, Code: "csrf"}
	errBadSetupCode   = &apiError{status: http.StatusForbidden, Code: "bad_setup_code"}
	errSetupDone      = &apiError{status: http.StatusConflict, Code: "setup_done"}
)

func tooMany(retry time.Duration) error {
	return &apiError{status: http.StatusTooManyRequests, Code: "too_many_attempts", retry: retry}
}

func invalid(field, reason string) error { return &model.FieldError{Field: field, Code: reason} }

func (s *server) fail(c *call, err error) {
	var field *model.FieldError
	var own *apiError
	switch {
	case errors.As(err, &field):
		respondError(c.w, http.StatusUnprocessableEntity, apiError{Code: "validation", Field: field.Field, Reason: field.Code})
	case errors.As(err, &own):
		if own.retry > 0 {
			c.w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(own.retry.Seconds()))))
		}
		respondError(c.w, own.status, *own)
	case errors.Is(err, store.ErrConflict):
		respondError(c.w, http.StatusConflict, apiError{Code: "conflict"})
	case errors.Is(err, store.ErrNotFound):
		respondError(c.w, http.StatusNotFound, apiError{Code: "not_found"})
	default:
		if !errors.Is(err, context.Canceled) { // the client has left
			s.Log.Error("panel request failed", "method", c.r.Method, "route", c.r.Pattern, "err", err)
		}
		respondError(c.w, http.StatusInternalServerError, apiError{Code: "internal"})
	}
}

func respondError(w http.ResponseWriter, status int, e apiError) {
	data, _ := json.Marshal(map[string]apiError{"error": e}) // strings only, cannot fail
	respond(w, status, data)
}

// ---- changes

// entry describes a change for the audit log.
type entry struct{ action, target, detail string }

// change runs fn, which reads, checks and writes the stored configuration, then
// records and activates the result. Changes run one at a time, and one that has
// begun is completed even when the browser goes away: a stored change that is
// not live would surprise at the next restart.
func (s *server) change(c *call, fn func(context.Context) (entry, error)) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx()), changeTimeout)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := fn(ctx)
	if err != nil {
		return err
	}
	var auditErr error
	if e.detail != "" || (e.action != "settings.update" && e.action != "domain.update") { // saved without a change
		auditErr = s.audit(ctx, c, e)
	}
	if err := s.Engine.Reload(ctx); err != nil {
		return fmt.Errorf("%s was stored but is not active: %v", e.action, err)
	}
	return auditErr
}

func (s *server) audit(ctx context.Context, c *call, e entry) error {
	err := s.Engine.Store.Audit(ctx, model.AuditEntry{At: s.now().Unix(), Actor: c.admin.Username,
		IP: clientIP(c.r).String(), Action: e.action, Target: e.target, Detail: e.detail})
	if err != nil {
		return fmt.Errorf("%s was not recorded in the audit log: %v", e.action, err)
	}
	return nil
}

// changed lists the JSON paths in which two versions of an object differ, e.g.
// "geo.mode,quota.bytes". It leaves the values out: some are secret.
func changed(before, after any) string {
	var paths []string
	var walk func(prefix string, a, b map[string]any)
	walk = func(prefix string, a, b map[string]any) {
		for k, v := range b {
			x, isObject := a[k].(map[string]any)
			if y, ok := v.(map[string]any); ok && isObject {
				walk(prefix+k+".", x, y)
			} else if !reflect.DeepEqual(a[k], v) {
				paths = append(paths, prefix+k)
			}
		}
	}
	walk("", toMap(before), toMap(after))
	slices.Sort(paths)
	return strings.Join(paths, ",")
}

func toMap(v any) (m map[string]any) {
	data, _ := json.Marshal(v) // plain structs of the model, cannot fail
	_ = json.Unmarshal(data, &m)
	return m
}
