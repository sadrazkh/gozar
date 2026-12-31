package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gozar/internal/api"
	"gozar/internal/cache"
	"gozar/internal/certs"
	"gozar/internal/checker"
	"gozar/internal/dnsd"
	"gozar/internal/edge"
	"gozar/internal/engine"
	"gozar/internal/geo"
	"gozar/internal/model"
	"gozar/internal/notify"
	"gozar/internal/store"
	"gozar/web"
)

// serve wires every subsystem together and runs until ctx ends. A listener
// that cannot start is reported in the panel instead of taking the others
// down; only the panel itself is essential.
func serve(ctx context.Context, cfg config, log *slog.Logger) error {
	started := time.Now()
	st, err := store.Open(cfg.db())
	if err != nil {
		return err
	}
	defer st.Close()

	geoDB := geo.Open(filepath.Join(cfg.data, "geo.mmdb"), log.With("sys", "geo"))
	eng, err := engine.New(ctx, st, geoDB, log.With("sys", "engine"))
	if err != nil {
		return err
	}
	objects, err := cache.New(filepath.Join(cfg.data, "cache"), log.With("sys", "cache"))
	if err != nil {
		return err
	}
	check := checker.New(eng, log.With("sys", "checker"))
	cert, err := certs.New(certs.Options{
		Dir:    filepath.Join(cfg.data, "certs"),
		Engine: eng,
		HostOK: check.HostOK,
		Log:    log.With("sys", "certs"),
	})
	if err != nil {
		return err
	}
	defer cert.Close()
	syncCerts := func() {
		if err := cert.Sync(ctx); err != nil {
			log.Error("certificate sync failed", "err", err)
		}
	}
	apply := func(s *engine.Snapshot) {
		geoDB.SetSource(s.Settings.GeoURL, s.Settings.GeoAutoUpdate)
		objects.SetMax(s.Settings.CacheMaxMB << 20)
		syncCerts()
	}
	apply(eng.Snapshot())
	eng.OnReload(apply)
	check.OnChange(syncCerts)

	alerts := notify.New(func() model.Settings { return eng.Snapshot().Settings }, log.With("sys", "notify"))
	eng.OnAlert(func(a model.Alert) {
		if err := alerts.Send(ctx, a); err != nil && !errors.Is(err, notify.ErrNotConfigured) {
			log.Error("alert not delivered", "kind", a.Kind, "domain", a.Domain, "err", err)
		}
	})

	status := &listeners{m: map[string]api.Listener{}}
	panel := api.New(api.Options{
		Engine: eng, Certs: cert, Checker: check, Geo: geoDB, Cache: objects, Notifier: alerts,
		ParseCert: certs.ParseCustom,
		Static:    web.Static(),
		Listeners: status.list,
		DBPath:    cfg.db(),
		Version:   version,
		StartedAt: started,
		Log:       log.With("sys", "api"),
	})

	panelLn, err := net.Listen("tcp", cfg.panel)
	status.set("panel", cfg.panel, err)
	if err != nil {
		return fmt.Errorf("panel: %w", err)
	}
	if n, err := st.AdminCount(ctx); err == nil && n == 0 {
		log.Warn("not set up yet, for the link to do it run: sudo gozar setup")
	}

	// The engine flushes counters after everything that produces them stopped.
	engCtx, stopEngine := context.WithCancel(context.Background())
	engDone := make(chan struct{})
	go func() { defer close(engDone); eng.Run(engCtx) }()
	defer func() { stopEngine(); <-engDone }()

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { geoDB.Run(ctx) })
	wg.Go(func() { check.Run(ctx) })

	httpLn, err := net.Listen("tcp", cfg.http)
	status.set("http", cfg.http, err)
	httpsLn, err2 := net.Listen("tcp", cfg.https)
	status.set("https", cfg.https, err2)
	if err := errors.Join(err, err2); err != nil {
		log.Error("visitors cannot be served", "err", err)
	}
	front := edge.New(edge.Options{
		Engine: eng, Cache: objects, Log: log.With("sys", "edge"),
		Panel: panel, TLS: cert.TLSConfig(), HasCert: cert.Has, ACME: cert.HTTPChallenge,
	})
	wg.Go(func() {
		if err := front.Serve(ctx, httpLn, httpsLn); err != nil {
			log.Error("edge stopped", "err", err)
		}
	})

	if cfg.dns != "off" {
		wg.Go(func() { serveDNS(ctx, dnsd.New(eng, log.With("sys", "dns")), cfg.dns, status, log) })
	}

	log.Info("gozar is running", "version", version, "panel", panelLn.Addr(), "http", cfg.http, "https", cfg.https, "dns", cfg.dns)
	srv := &http.Server{
		Handler:           panel,
		TLSConfig:         cert.PanelTLSConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.With("sys", "panel").Handler(), slog.LevelDebug),
	}
	wg.Go(func() {
		<-ctx.Done()
		log.Info("shutting down")
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(stop)
	})
	if err := srv.ServeTLS(panelLn, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("panel: %w", err)
	}
	return nil
}

// serveDNS keeps trying: right after boot, an address may not be up yet.
func serveDNS(ctx context.Context, srv *dnsd.Server, spec string, status *listeners, log *slog.Logger) {
	for {
		addrs, err := dnsd.ListenAddrs(spec)
		if err == nil {
			status.set("dns", strings.Join(addrs, ", "), nil)
			err = srv.Serve(ctx, addrs)
		}
		if ctx.Err() != nil {
			return
		}
		status.set("dns", spec, err)
		log.Error("DNS is not running, retrying in 30s", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// listeners is the state of the server's ports as shown in the panel.
type listeners struct {
	mu sync.Mutex
	m  map[string]api.Listener
}

func (l *listeners) set(name, addr string, err error) {
	v := api.Listener{Name: name, Addr: addr, OK: err == nil}
	if err != nil {
		v.Error = err.Error()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m[name] = v
}

func (l *listeners) list() []api.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []api.Listener{}
	for _, name := range []string{"http", "https", "dns", "panel"} {
		if v, ok := l.m[name]; ok {
			out = append(out, v)
		}
	}
	return out
}
