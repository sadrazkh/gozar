package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// connectBudget is when to stop trying further origins.
const connectBudget = 12 * time.Second

// proxy forwards the request to the origin.
func (v *visit) proxy() {
	in := v.r.WithContext(v.r.Context())
	if v.r.ContentLength != 0 {
		stall := v.s.timeouts.stall
		if v.r.ContentLength < 0 && v.r.ProtoMajor == 2 {
			stall = v.s.timeouts.idle // may be a stream, e.g. gRPC
		}
		v.upload = &upload{body: &body{src: v.r.Body, rc: v.m.rc, stall: stall}, m: v.m}
		defer v.upload.Close()
		in.Body = v.upload
		// Otherwise net/http swallows the rest of the body before it sends a
		// response, behind the meter's back.
		v.m.rc.EnableFullDuplex()
	}
	rp := httputil.ReverseProxy{
		Rewrite:        v.rewrite,
		Transport:      roundTripper(v.roundTrip),
		ModifyResponse: v.modify,
		ErrorHandler:   v.proxyError,
		ErrorLog:       v.s.quiet,
		BufferPool:     &buffers,
		// Responses of unknown length and event streams are always flushed at
		// once. This is for the others when the origin is slow.
		FlushInterval: 50 * time.Millisecond,
	}
	defer func() {
		// ReverseProxy writes trailers past the meter.
		if v.res != nil {
			v.m.count(0, headerSize(v.res.Trailer))
		}
	}()
	rp.ServeHTTP(v.m, in)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// rewrite prepares the header the origin sees. ReverseProxy has already
// removed hop-by-hop headers and the visitor's own X-Forwarded-*.
func (v *visit) rewrite(p *httputil.ProxyRequest) {
	out := p.Out
	u := requestPath(p.In.URL)
	out.URL = &u
	out.Host = originHost(v.route)

	h := out.Header
	// Claims about the visitor's identity that some origins believe.
	for _, k := range []string{"True-Client-Ip", "Cf-Connecting-Ip", "Cf-Ipcountry", "X-Client-Ip", "X-Cluster-Client-Ip",
		"Fastly-Client-Ip", "X-Visitor-Country", "X-Host", "X-Original-Host"} {
		h.Del(k)
	}
	// And about the URL, which could end up in the links of a cached page.
	for k := range h {
		if strings.HasPrefix(k, "X-Forwarded-") {
			delete(h, k)
		}
	}
	h.Set("X-Forwarded-For", v.ip.String())
	h.Set("X-Real-IP", v.ip.String())
	h.Set("X-Forwarded-Proto", scheme(v.r))
	h.Set("X-Forwarded-Host", v.route.Host)
	if v.country != "" {
		h.Set("X-Visitor-Country", v.country)
	}
	// RFC 8586. Not Via: nginx stops compressing for requests that carry it,
	// and the visitors' traffic is what the owner pays for.
	h.Add("CDN-Loop", v.s.id)

	// An h2c tunnel would carry requests nobody looks at.
	if strings.Contains(strings.ToLower(h.Get("Upgrade")), "h2c") {
		h.Del("Upgrade")
		h.Del("Connection")
		h.Del("Http2-Settings")
	}
}

// Stages of an attempt to reach an origin.
const (
	stageNone      = iota
	stageConnect   // waiting for a connection
	stageConnected // the request may have been sent
)

// attemptBody survives the transport closing it after a failed dial, so the
// next origin can still read it.
type attemptBody struct {
	*upload
	stage *atomic.Int32
}

func (b attemptBody) Close() error {
	if b.stage.Load() == stageConnected {
		return b.upload.Close()
	}
	return nil
}

// roundTrip sends the request to the first origin that accepts a connection.
// Once there is one, the request is never sent again elsewhere: it may have
// had an effect.
func (v *visit) roundTrip(r *http.Request) (*http.Response, error) {
	u := *r.URL
	u.Scheme = v.d.OriginScheme
	pool := v.s.origins.pool(keyFor(v.d, v.set, r.Host))
	if v.upload != nil && len(r.Trailer) > 0 {
		v.upload.eof = func() {
			for k := range r.Trailer {
				r.Trailer[k] = v.r.Trailer[k]
			}
		}
	}

	var addrs []string
	for _, o := range v.s.engine.Origins(v.route) {
		addrs = append(addrs, net.JoinHostPort(o.Addr, strconv.Itoa(v.d.OriginPort(o))))
	}
	v.s.origins.order(addrs)

	giveUp := v.start.Add(connectBudget)
	err := errors.New("no origin")
	for _, addr := range addrs {
		var stage atomic.Int32
		ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GetConn: func(string) { stage.Store(stageConnect) },
			GotConn: func(httptrace.GotConnInfo) { stage.Store(stageConnected) },
		})
		out := r.WithContext(ctx)
		target := u
		target.Host = addr
		out.URL = &target
		if v.upload != nil {
			out.Body = attemptBody{v.upload, &stage}
		}
		var res *http.Response
		if res, err = pool.RoundTrip(out); err == nil {
			return res, nil
		}
		if stage.Load() != stageConnect || r.Context().Err() != nil {
			break
		}
		v.s.origins.avoid(addr)
		v.s.log.Debug("origin unreachable", "domain", v.d.Name, "origin", addr, "err", err)
		if time.Now().After(giveUp) {
			break
		}
	}
	return nil, err
}

// modify adjusts the origin's response before it goes to the visitor.
func (v *visit) modify(res *http.Response) error {
	v.res = res
	if res.StatusCode == http.StatusSwitchingProtocols {
		if rwc, ok := res.Body.(io.ReadWriteCloser); ok {
			res.Body = newBackend(rwc, v.s.timeouts.idle)
		}
		return nil
	}
	// It would send visitors past the edge, or to a port nobody listens on.
	res.Header.Del("Alt-Svc")
	if _, ok := res.Header["Content-Type"]; !ok {
		v.m.Header()["Content-Type"] = nil // do not let net/http guess one
	}
	if v.cache != "" {
		if v.fill != nil && v.fill.Store(res) {
			v.cache = "MISS"
		}
		res.Header.Set("X-Cache", v.cache)
	}
	return nil
}

// backend is the origin's side of an upgraded connection. ReverseProxy waits
// for both sides to finish, so an origin that ignores the visitor's goodbye
// would hold on to everything for ever.
type backend struct {
	io.ReadWriteCloser
	idle  time.Duration
	timer *time.Timer
}

func newBackend(c io.ReadWriteCloser, idle time.Duration) *backend {
	return &backend{c, idle, time.AfterFunc(idle, func() { c.Close() })}
}

func (b *backend) Read(p []byte) (int, error) {
	n, err := b.ReadWriteCloser.Read(p)
	b.timer.Reset(b.idle)
	return n, err
}

func (b *backend) Write(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	return b.ReadWriteCloser.Write(p)
}

func (b *backend) Close() error {
	b.timer.Stop()
	return b.ReadWriteCloser.Close()
}

func (b *backend) CloseWrite() error {
	if cw, ok := b.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return b.Close()
}

// proxyError answers for an origin that did not.
func (v *visit) proxyError(_ http.ResponseWriter, r *http.Request, err error) {
	var visitor visitorError
	var netErr net.Error
	switch {
	case v.m.status != 0:
		// Too late for a page, e.g. after a protocol switch.
	case errors.Is(err, errCut):
		v.refuse(http.StatusServiceUnavailable, v.overReason())
	case r.Context().Err() != nil || errors.As(err, &visitor):
		if errors.Is(err, os.ErrDeadlineExceeded) {
			v.m.status = http.StatusRequestTimeout
		}
		panic(http.ErrAbortHandler) // nobody is listening
	default:
		v.s.log.Debug("proxying failed", "domain", v.d.Name, "err", err)
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			v.fail(http.StatusGatewayTimeout, reasonOriginTimeout)
		} else {
			v.fail(http.StatusBadGateway, reasonOriginDown)
		}
	}
}
