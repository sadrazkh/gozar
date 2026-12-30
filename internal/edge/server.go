// Package edge is the reverse proxy visitors talk to. It serves only hostnames
// an admin added, applies the engine's decisions, and counts every byte while
// it flows.
package edge

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"gozar/internal/cache"
	"gozar/internal/engine"
)

const (
	drainTimeout = 20 * time.Second
	// maxConnsPerIP stops trivial floods. It is generous because mobile
	// carriers put hundreds of subscribers behind one address.
	maxConnsPerIP = 1024
)

// Options configures a Server.
type Options struct {
	Engine *engine.Engine
	Cache  *cache.Cache // may be nil
	Log    *slog.Logger
	Panel  http.Handler // served on Settings.PanelHost over HTTPS only; may be nil
	TLS    *tls.Config  // for the HTTPS listener
	// HasCert reports whether HTTPS would work for a host. Until it does,
	// visitors are not sent from HTTP to HTTPS; nil means it always does.
	HasCert func(host string) bool
	// ACME answers HTTP-01 challenges on the plain listener; may be nil. It
	// handles only its own tokens and calls next for everything else.
	ACME func(next http.Handler) http.Handler
}

// Server is the edge. Create it with New.
type Server struct {
	engine *engine.Engine
	cache  *cache.Cache
	log    *slog.Logger
	quiet  *log.Logger // for net/http, whose errors are mostly the visitors'
	panel  http.Handler
	tls    *tls.Config
	acme   func(http.Handler) http.Handler
	secure func(host string) bool

	id       string // marks requests that passed through this server
	origins  *origins
	timeouts timeouts
	active   atomic.Int64 // running handlers

	mu     sync.Mutex
	limits map[int64]*limits // by domain ID
	conns  map[netip.Addr]int
}

type timeouts struct {
	stall time.Duration // a visitor who neither sends nor takes data
	idle  time.Duration // upgraded connections and open-ended request streams
	drain time.Duration
}

// New prepares a server. It follows the engine's configuration by itself.
func New(o Options) *Server {
	s := &Server{
		engine: o.Engine, cache: o.Cache, log: o.Log, panel: o.Panel, tls: o.TLS, acme: o.ACME,
		quiet:    slog.NewLogLogger(o.Log.Handler(), slog.LevelDebug),
		id:       "gozar-" + rand.Text()[:12],
		origins:  newOrigins(),
		timeouts: timeouts{stall: time.Minute, idle: 10 * time.Minute, drain: drainTimeout},
		limits:   map[int64]*limits{},
		conns:    map[netip.Addr]int{},
	}
	if s.secure = o.HasCert; s.secure == nil {
		s.secure = func(string) bool { return true }
	}
	o.Engine.OnReload(s.reload)
	return s
}

// reload drops what belongs to deleted or changed domains.
func (s *Server) reload(snap *engine.Snapshot) {
	s.origins.prune(snap)
	s.mu.Lock()
	var gone []int64
	for id := range s.limits {
		if snap.Domain(id) == nil {
			delete(s.limits, id)
			gone = append(gone, id)
		}
	}
	s.mu.Unlock()
	if s.cache == nil {
		return
	}
	for _, id := range gone {
		s.cache.Purge(id, "")
	}
	for _, d := range snap.Domains {
		if !d.Cache.Enabled {
			s.cache.Purge(d.ID, "") // or turning it on again would revive old objects
		}
	}
}

func (s *Server) limitsOf(domainID int64) *limits {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.limits[domainID]
	if l == nil {
		l = &limits{}
		s.limits[domainID] = l
	}
	return l
}

// Serve accepts visitors on both listeners, either of which may be nil, until
// ctx ends. Then it lets running requests finish for up to 20 seconds, closes
// everything and returns nil.
func (s *Server) Serve(ctx context.Context, httpLn, httpsLn net.Listener) error {
	base, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	handler := http.Handler(http.HandlerFunc(s.handle))
	plain, secure := s.newServer(base, handler), s.newServer(base, handler)
	if s.acme != nil {
		plain.Handler = s.acme(handler)
	}
	secure.TLSConfig = s.tls

	errs := make(chan error, 2)
	running := 0
	if httpLn != nil {
		running++
		go func() { errs <- plain.Serve(&listener{httpLn, s}) }()
	}
	if httpsLn != nil {
		running++
		go func() { errs <- secure.ServeTLS(&listener{httpsLn, s}, "", "") }()
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
		running--
	}

	drain, cancel := context.WithTimeout(base, s.timeouts.drain)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range []*http.Server{plain, secure} {
		wg.Go(func() {
			if err := srv.Shutdown(drain); err != nil {
				srv.Close()
			}
		})
	}
	wg.Wait()
	abort() // ends upgraded connections, which Shutdown does not know about
	for ; running > 0; running-- {
		<-errs
	}
	// Handlers have nothing left to wait for. Give them a moment to count
	// their last bytes.
	for end := time.Now().Add(3 * time.Second); s.active.Load() > 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	s.origins.close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) newServer(base context.Context, h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		BaseContext:       func(net.Listener) context.Context { return base },
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: 128},
		ErrorLog:          s.quiet,
	}
}

// listener refuses clients that hold too many connections.
type listener struct {
	net.Listener
	s *Server
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		who := clientKey(addrOf(c.RemoteAddr().String()))
		if !l.s.connect(who) {
			c.Close()
			continue
		}
		return &countedConn{Conn: c, done: sync.OnceFunc(func() { l.s.disconnect(who) })}, nil
	}
}

func (s *Server) connect(who netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns[who] >= maxConnsPerIP {
		return false
	}
	s.conns[who]++
	return true
}

func (s *Server) disconnect(who netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns[who]--; s.conns[who] <= 0 {
		delete(s.conns, who)
	}
}

type countedConn struct {
	net.Conn
	done func()
}

func (c *countedConn) Close() error {
	c.done()
	return c.Conn.Close()
}

func (c *countedConn) CloseWrite() error { return closeWrite(c.Conn) }

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// addrOf parses the address of a connection.
func addrOf(remote string) netip.Addr {
	ap, _ := netip.ParseAddrPort(remote)
	return ap.Addr().Unmap().WithZone("")
}

// clientKey is what one visitor controls: an IPv4 address or an IPv6 /64.
func clientKey(a netip.Addr) netip.Addr {
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.Addr()
	}
	return a
}
