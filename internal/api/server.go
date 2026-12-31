package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"gozar/internal/model"
)

const geoTimeout = 60 * time.Second

// ---- settings

// withoutSecrets is how settings leave the server.
func withoutSecrets(v model.Settings) model.Settings {
	v.Notify.TelegramTokenSet = v.Notify.TelegramToken != ""
	v.Notify.TelegramToken = ""
	v.GeoOverrides = orEmpty(v.GeoOverrides)
	return v
}

func (s *server) getSettings(c *call) error {
	v, err := s.Engine.Store.Settings(c.ctx())
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, withoutSecrets(v))
}

func (s *server) putSettings(c *call) error {
	var v model.Settings
	if err := c.decode(&v); err != nil {
		return err
	}
	err := s.change(c, func(ctx context.Context) (entry, error) {
		old, err := s.Engine.Store.Settings(ctx)
		if err != nil {
			return entry{}, err
		}
		switch strings.TrimSpace(v.Notify.TelegramToken) {
		case "":
			v.Notify.TelegramToken = old.Notify.TelegramToken
		case "-":
			v.Notify.TelegramToken = ""
		}
		if err := v.Normalize(); err != nil {
			return entry{}, err
		}
		if err := s.stillFits(&old, &v); err != nil {
			return entry{}, err
		}
		return entry{"settings.update", "", changed(old, v)}, s.Engine.Store.SaveSettings(ctx, v)
	})
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, withoutSecrets(v))
}

// stillFits refuses settings that would break a domain already being served.
func (s *server) stillFits(old, set *model.Settings) error {
	snap := s.Engine.Snapshot()
	if set.PanelHost != "" && snap.Route(set.PanelHost) != nil {
		return invalid("panel_host", "in_use")
	}
	for _, ds := range snap.Domains {
		if ds.Mode != model.ModeProxy {
			if old.EdgeZone != "" && set.EdgeZone == "" {
				return invalid("edge_zone", "in_use")
			}
			if old.EdgeIPv4 != "" && set.EdgeIPv4 == "" {
				return invalid("edge_ipv4", "in_use")
			}
		}
		for _, r := range snap.Routes(ds.ID) {
			if reserved(r.Host, set) {
				return invalid("edge_zone", "in_use")
			}
			for _, o := range r.Origins {
				a, err := netip.ParseAddr(o.Addr)
				if err != nil {
					continue // a hostname
				}
				switch { // the edge would proxy to itself
				case a.String() == set.EdgeIPv4:
					return invalid("edge_ipv4", "in_use")
				case a.String() == set.EdgeIPv6:
					return invalid("edge_ipv6", "in_use")
				}
			}
		}
	}
	return nil
}

func (s *server) testNotify(c *call) error {
	set := s.Engine.Snapshot().Settings
	n := &set.Notify
	if n.WebhookURL == "" && (n.TelegramToken == "" || n.TelegramChatID == "") {
		return invalid("notify", "not_configured")
	}
	if err := s.Notifier.Send(c.ctx(), model.Alert{Kind: "test", At: s.now().Unix()}); err != nil {
		// HTTP errors quote the URL, which contains the bot token.
		text := err.Error()
		if n.TelegramToken != "" {
			text = strings.ReplaceAll(text, n.TelegramToken, "***")
		}
		s.Log.Warn("test notification failed", "err", text)
		return invalid("notify", "delivery_failed")
	}
	return c.noContent()
}

func (s *server) updateGeo(c *call) error {
	ctx, cancel := context.WithTimeout(c.ctx(), geoTimeout)
	defer cancel()
	if err := s.Geo.Update(ctx); err != nil {
		s.Log.Warn("GeoIP update failed", "err", err)
		return invalid("geo_url", "download_failed")
	}
	if err := s.audit(c.ctx(), c, entry{"geo.update", "", ""}); err != nil {
		return err
	}
	return c.json(http.StatusOK, s.Geo.Info())
}

// ---- system

type systemView struct {
	Version     string           `json:"version"`
	Go          string           `json:"go"`
	OS          string           `json:"os"`
	StartedAt   int64            `json:"started_at"`
	Listeners   []Listener       `json:"listeners"`
	Geo         model.GeoInfo    `json:"geo"`
	Cache       model.CacheStats `json:"cache"`
	DBBytes     int64            `json:"db_bytes"`
	Goroutines  int              `json:"goroutines"`
	MemBytes    uint64           `json:"mem_bytes"`
	DetectedIPs []string         `json:"detected_ips"`
}

func (s *server) system(c *call) error {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	v := systemView{
		Version: s.Version, Go: runtime.Version(), OS: runtime.GOOS + "/" + runtime.GOARCH,
		StartedAt: s.StartedAt.Unix(), Listeners: orEmpty(s.Listeners()),
		Geo: s.Geo.Info(), Cache: s.Cache.Stats(),
		Goroutines: runtime.NumGoroutine(), MemBytes: mem.Sys - mem.HeapReleased, DetectedIPs: s.detectedIPs(),
	}
	for _, suffix := range []string{"", "-wal"} {
		if fi, err := os.Stat(s.DBPath + suffix); err == nil { // the write-ahead log comes and goes
			v.DBBytes += fi.Size()
		}
	}
	return c.json(http.StatusOK, v)
}

func (s *server) detectedIPs() []string {
	ips, err := PublicIPs()
	if err != nil {
		s.Log.Warn("listing network interfaces failed", "err", err)
	}
	return orEmpty(ips)
}

// PublicIPs returns the public addresses of this machine, IPv4 first. Behind
// NAT there are none.
func PublicIPs() ([]string, error) {
	addrs, err := net.InterfaceAddrs()
	var v4, v6 []string
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || !model.PublicAddr(p.Addr()) {
			continue
		}
		list := &v6
		if p.Addr().Is4() {
			list = &v4
		}
		if ip := p.Addr().String(); !slices.Contains(*list, ip) {
			*list = append(*list, ip)
		}
	}
	return append(v4, v6...), err
}

func (s *server) auditLog(c *call) error {
	before, limit := int64(0), int64(50)
	for name, v := range map[string]*int64{"before": &before, "limit": &limit} {
		text := c.r.URL.Query().Get(name)
		if text == "" {
			continue
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n < 0 {
			return errBadJSON
		}
		*v = n
	}
	entries, err := s.Engine.Store.AuditLog(c.ctx(), before, int(min(limit, 200)))
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]any{"entries": entries})
}

// backup sends a copy of the database. The copy lives next to the original, in
// a directory only we can read, because that is where its size is known to fit.
func (s *server) backup(c *call) error {
	if !s.backingUp.TryLock() {
		return tooMany(10 * time.Second)
	}
	defer s.backingUp.Unlock()
	dir, err := os.MkdirTemp(filepath.Dir(s.DBPath), ".backup-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			s.Log.Error("removing a temporary backup failed", "dir", dir, "err", err)
		}
	}()
	path := filepath.Join(dir, "gozar.db")
	if err := s.Engine.Store.Backup(c.ctx(), path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := s.audit(c.ctx(), c, entry{"backup.download", "", ""}); err != nil {
		return err
	}
	set := s.Engine.Snapshot().Settings
	name := "gozar-backup-" + s.now().In(set.Location()).Format("20060102-1504") + ".db"
	h := c.w.Header()
	h.Set("Content-Type", "application/vnd.sqlite3")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if _, err := io.Copy(patientWriter{c.w, http.NewResponseController(c.w)}, f); err != nil {
		s.Log.Warn("backup download was cut off", "err", err)
	}
	return nil
}

// patientWriter allows a download any length of time as long as it moves.
type patientWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (p patientWriter) Write(b []byte) (int, error) {
	_ = p.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	return p.w.Write(b)
}
