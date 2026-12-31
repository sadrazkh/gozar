package api

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gozar/internal/model"
)

type firstRun struct {
	Code        string `json:"code"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	DefaultLang string `json:"default_lang"`
	EdgeIPv4    string `json:"edge_ipv4"`
	PanelHost   string `json:"panel_host"`
	EdgeZone    string `json:"edge_zone"`
}

func (f *fixture) setupCode() string {
	f.T.Helper()
	code, err := NewSetupCode(strings.TrimSuffix(f.s.setupPath(), setupFile))
	if err != nil {
		f.T.Fatal(err)
	}
	return code
}

func TestFirstRunCreatesTheAdminOnce(t *testing.T) {
	t.Parallel()
	f := fresh(t, func(s *model.Settings) { s.EdgeIPv4, s.EdgeIPv6, s.EdgeZone, s.CacheMaxMB = "", "", "", 77 })
	if body := f.do("GET", "/api/setup", nil).want(200).Body.String(); body != `{"needed":true}` {
		t.Errorf("before: %s", body)
	}
	in := firstRun{Code: f.setupCode(), Username: " Sara ", Password: password, DefaultLang: "en",
		EdgeIPv4: "198.51.100.7", PanelHost: "Panel.Example.com", EdgeZone: "cdn.example.com"}
	f.do("POST", "/api/setup/code", map[string]string{"code": in.Code}).want(200)

	r := f.do("POST", "/api/setup", in).want(200)
	var me meView
	r.into(&me)
	if me.Username != "Sara" || me.DefaultLang != "en" || !me.Setup.EdgeIPv4 || !me.Setup.EdgeZone {
		t.Errorf("me %+v", me)
	}
	if e := f.lastAudit(); e.Action != "setup.finish" || e.Actor != "Sara" {
		t.Errorf("audit %+v", e)
	}
	set := f.Snapshot().Settings
	if set.EdgeIPv4 != "198.51.100.7" || set.PanelHost != "panel.example.com" || set.EdgeZone != "cdn.example.com" || set.CacheMaxMB != 77 {
		t.Errorf("active settings %+v", set)
	}
	if _, err := os.Stat(f.s.setupPath()); !os.IsNotExist(err) {
		t.Error("the used code is still there")
	}

	// The caller is logged in, and nobody can do it again, not even with a new code.
	f.cookie = r.Result().Cookies()[0].Value
	f.do("GET", "/api/me", nil).want(200)
	f.cookie = ""
	f.do("POST", "/api/setup", in).fails(409, "setup_done")
	in.Code, in.Username = f.setupCode(), "mallory"
	f.do("POST", "/api/setup", in).fails(409, "setup_done")
	f.do("POST", "/api/setup/code", map[string]string{"code": in.Code}).fails(409, "setup_done")
	if body := f.do("GET", "/api/setup", nil).want(200).Body.String(); body != `{"needed":false}` {
		t.Errorf("after: %s", body)
	}
	f.login("sara", password).want(200)
}

func TestFirstRunNeedsTheCodeFromTheServer(t *testing.T) {
	t.Parallel()
	f := fresh(t, nil)
	in := firstRun{Username: "mallory", Password: password, DefaultLang: "fa", EdgeIPv4: "198.51.100.1"}
	f.do("POST", "/api/setup", in).fails(403, "bad_setup_code") // none was made yet
	old := f.setupCode()
	code := f.setupCode()
	in.Code = old
	f.do("POST", "/api/setup", in).fails(403, "bad_setup_code") // replaced
	for range freeAttempts - 2 {
		f.do("POST", "/api/setup/code", map[string]string{"code": "guess"}).fails(403, "bad_setup_code")
	}
	in.Code = code
	f.do("POST", "/api/setup", in).fails(429, "too_many_attempts") // guessing locks like a login does
	if n, _ := f.Store.AdminCount(t.Context()); n != 0 {
		t.Fatal("somebody without the code became admin")
	}
	f.clock = f.clock.Add(time.Minute)
	f.do("POST", "/api/setup", in).want(200)
}

func TestFirstRunStoresNothingWhenSomethingIsWrong(t *testing.T) {
	t.Parallel()
	f := fresh(t, nil)
	good := firstRun{Code: f.setupCode(), Username: "sara", Password: password, DefaultLang: "fa", EdgeIPv4: "198.51.100.9"}
	for want, spoil := range map[string]func(*firstRun){
		"username: required":         func(v *firstRun) { v.Username = " " },
		"username: too_long":         func(v *firstRun) { v.Username = strings.Repeat("x", 65) },
		"password: too_short":        func(v *firstRun) { v.Password = "123456789" },
		"default_lang: invalid":      func(v *firstRun) { v.DefaultLang = "de" },
		"edge_ipv4: required":        func(v *firstRun) { v.EdgeIPv4 = "" },
		"edge_ipv4: invalid_address": func(v *firstRun) { v.EdgeIPv4 = "2001:db8::1" },
		"panel_host: invalid_host":   func(v *firstRun) { v.PanelHost = "not a host" },
		"edge_zone: invalid_host":    func(v *firstRun) { v.EdgeZone = "x" },
	} {
		in := good
		spoil(&in)
		f.do("POST", "/api/setup", in).fails(422, want)
	}
	if n, _ := f.Store.AdminCount(t.Context()); n != 0 || f.Snapshot().Settings.EdgeIPv4 != "198.51.100.1" {
		t.Error("a refused setup left something behind")
	}
	f.do("POST", "/api/setup", good).want(200) // the code still works
}

func TestTwoFirstRunsAtOnceMakeOneAdmin(t *testing.T) {
	t.Parallel()
	f := fresh(t, nil)
	in := firstRun{Code: f.setupCode(), Password: password, DefaultLang: "fa", EdgeIPv4: "198.51.100.1"}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, name := range []string{"one", "two"} {
		wg.Go(func() {
			in := in
			in.Username = name
			codes[i] = f.do("POST", "/api/setup", in).Code
		})
	}
	wg.Wait()
	if n, _ := f.Store.AdminCount(t.Context()); n != 1 || codes[0]+codes[1] != 200+409 {
		t.Errorf("%d admins, answers %v", n, codes)
	}
}

func TestCheckingTheServersOwnNames(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.test.net" })
	f.certs.state = "issuing"
	f.checker.status = model.DNSStatus{State: "partial", Hosts: []model.DNSHost{{Host: "panel.test.net", OK: true, Found: []string{}}}}
	var v serverCheck
	f.do("POST", "/api/settings/check", nil).want(200).into(&v)
	if v.DNS.State != "partial" || v.PanelCert == nil || v.PanelCert.Host != "panel.test.net" || v.PanelCert.State != "issuing" {
		t.Errorf("got %+v", v)
	}
	if len(f.checker.checked) != 1 || f.checker.checked[0] != model.ServerID {
		t.Errorf("checked %v", f.checker.checked)
	}
}
