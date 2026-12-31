package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"gozar/internal/model"
	"gozar/internal/store"
)

// The first run. A fresh server has no admin, and anybody can find its panel.
// Whoever creates the admin has to know a code that is made on the server
// itself. It works until there is an admin, whichever way that came about.

const setupFile = "setup-code" // next to the database, holds the code's hash

// NewSetupCode returns the code for POST /api/setup and replaces an earlier one.
func NewSetupCode(dataDir string) (string, error) {
	code := randomToken(20)
	return code, os.WriteFile(filepath.Join(dataDir, setupFile), []byte(hashToken(code)), 0o600)
}

func (s *server) setupPath() string { return filepath.Join(filepath.Dir(s.DBPath), setupFile) }

func (s *server) setupNeeded(c *call) error {
	n, err := s.Engine.Store.AdminCount(c.ctx())
	if err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]bool{"needed": n == 0})
}

// mayCreateAdmin checks the code of a caller who wants to do the setup.
func (s *server) mayCreateAdmin(c *call, code string) error {
	n, err := s.Engine.Store.AdminCount(c.ctx())
	if err != nil {
		return err
	}
	if n > 0 {
		return errSetupDone
	}
	want, err := os.ReadFile(s.setupPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	client := clientKey(c.r)
	if wait := s.guard.attempt(client, "", s.now()); wait > 0 {
		return tooMany(wait)
	}
	if len(want) == 0 || subtle.ConstantTimeCompare(want, []byte(hashToken(code))) != 1 {
		s.Log.Warn("wrong setup code", "ip", clientIP(c.r))
		return errBadSetupCode
	}
	s.guard.forgive(client, "")
	return nil
}

func (s *server) checkSetupCode(c *call) error {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if err := s.mayCreateAdmin(c, in.Code); err != nil {
		return err
	}
	return c.json(http.StatusOK, map[string]any{"detected_ips": s.detectedIPs()})
}

// setUp creates the admin, stores what the server has to know about itself and
// logs the caller in.
func (s *server) setUp(c *call) error {
	var in struct {
		Code        string `json:"code"`
		Username    string `json:"username"`
		Password    string `json:"password"`
		DefaultLang string `json:"default_lang"`
		EdgeIPv4    string `json:"edge_ipv4"`
		PanelHost   string `json:"panel_host"`
		EdgeZone    string `json:"edge_zone"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if err := s.mayCreateAdmin(c, in.Code); err != nil {
		return err
	}
	name, err := CleanUsername(in.Username)
	if err != nil {
		return err
	}
	if utf8.RuneCountInString(in.Password) < minPassword {
		return invalid("password", "too_short")
	}
	if strings.TrimSpace(in.EdgeIPv4) == "" {
		return invalid("edge_ipv4", "required")
	}
	var hash string
	if slotErr := s.withHashSlot(c.ctx(), false, func() { hash, err = HashPassword(in.Password) }); slotErr != nil {
		return slotErr
	}
	if err != nil {
		return err
	}
	c.admin.Username = name // for the audit log
	err = s.change(c, func(ctx context.Context) (entry, error) {
		old, err := s.Engine.Store.Settings(ctx)
		if err != nil {
			return entry{}, err
		}
		set := old
		set.DefaultLang, set.EdgeIPv4, set.PanelHost, set.EdgeZone = in.DefaultLang, in.EdgeIPv4, in.PanelHost, in.EdgeZone
		if err := set.Normalize(); err != nil {
			return entry{}, err
		}
		if err := s.stillFits(&old, &set); err != nil {
			return entry{}, err
		}
		err = s.Engine.Store.FirstAdmin(ctx, name, hash, set)
		if errors.Is(err, store.ErrConflict) {
			return entry{}, errSetupDone
		}
		return entry{"setup.finish", name, ""}, err
	})
	if err != nil {
		return err
	}
	if err := os.Remove(s.setupPath()); err != nil {
		s.Log.Warn("removing the used setup code failed", "err", err) // it is of no use any more
	}
	if c.admin, err = s.Engine.Store.Admin(c.ctx(), name); err != nil {
		return err
	}
	token := randomToken(32)
	if err := s.startSession(c, c.admin, token); err != nil {
		return err
	}
	s.setCookie(c, token, int(sessionLife/time.Second))
	return s.me(c)
}

// CleanUsername trims and checks the name of an admin.
func CleanUsername(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", invalid("username", "required")
	case len(name) > 64:
		return "", invalid("username", "too_long")
	}
	return name, nil
}

type serverCheck struct {
	DNS model.DNSStatus `json:"dns"`
	// PanelCert is nil without a name for the panel.
	PanelCert *model.CertStatus `json:"panel_cert"`
}

// checkServer looks up the server's own names in public DNS.
func (s *server) checkServer(c *call) error {
	status, err := s.Checker.CheckNow(c.ctx(), model.ServerID)
	if err != nil {
		return err
	}
	v := serverCheck{DNS: status}
	if host := s.Engine.Snapshot().Settings.PanelHost; host != "" {
		if list := s.Certs.Status(&model.Domain{TLSMode: model.TLSAuto, Enabled: true}, []string{host}); len(list) > 0 {
			v.PanelCert = &list[0]
		}
	}
	return c.json(http.StatusOK, v)
}
