package api

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"gozar/internal/model"
)

type creds struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (f *fixture) login(user, pw string) *reply {
	f.T.Helper()
	return f.do("POST", "/api/login", creds{user, pw})
}

func TestPasswordHashes(t *testing.T) {
	t.Parallel()
	h := passwordHash()
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("not a PHC string: %s", h)
	}
	if !CheckPassword(h, password) || CheckPassword(h, password+"x") || CheckPassword(h, "") {
		t.Error("wrong answer")
	}
	// Hashes made with other costs stay valid when the constants change.
	b64 := base64.RawStdEncoding.EncodeToString
	other := "$argon2id$v=19$m=64,t=1,p=2$" + b64([]byte("saltsalt")) + "$" + b64(argon2.IDKey([]byte("pw"), []byte("saltsalt"), 1, 64, 2, 16))
	if !CheckPassword(other, "pw") || CheckPassword(other, "pW") {
		t.Error("parameters are not read from the hash")
	}
	for _, broken := range []string{"", "x", "$argon2id$v=19$m=64,t=0,p=1$c2FsdA$aGFzaA", "$argon2id$v=19$m=64,t=1,p=0$c2FsdA$aGFzaA",
		"$argon2i$v=19$m=64,t=1,p=1$c2FsdA$aGFzaA", "$argon2id$v=19$m=64,t=1,p=1$c2FsdA$", "$argon2id$v=19$m=64,t=1,p=1$*$*"} {
		if CheckPassword(broken, "") {
			t.Errorf("%q matched", broken)
		}
	}
	if decoy, err := decoyHash(); err != nil || decoy[:30] != h[:30] {
		t.Error("the decoy costs something else than a real hash")
	}
}

func TestLoginStartsASessionThatEndsWithLogoutOrTime(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.cookie = ""
	r := f.login("ROOT", password).want(200) // names are not case sensitive
	c := r.Result().Cookies()[0]
	if c.Name != "gozar_session" || !c.HttpOnly || c.Secure || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 7*24*3600 || len(c.Value) != 43 {
		t.Errorf("cookie %+v", c)
	}
	var me meView
	r.into(&me)
	if me.Username != "root" || !me.Setup.EdgeIPv4 || !me.Setup.EdgeZone || !me.Setup.Geo || me.Setup.Domains {
		t.Errorf("me %+v", me)
	}
	if e := f.lastAudit(); e.Action != "session.login" || e.Actor != "root" || e.IP != "192.0.2.10" {
		t.Errorf("audit %+v", e)
	}
	secure := f.do("POST", "/api/login", creds{"root", password}, func(r *http.Request) { r.TLS = &tls.ConnectionState{} })
	if !secure.Result().Cookies()[0].Secure {
		t.Error("cookie over TLS is not Secure")
	}

	f.cookie = c.Value
	f.do("GET", "/api/me", nil).want(200)
	f.do("POST", "/api/logout", nil).want(204)
	f.do("GET", "/api/me", nil).fails(401, "unauthorized")

	f.cookie = secure.Result().Cookies()[0].Value
	f.clock = f.clock.Add(sessionLife - time.Minute)
	f.do("GET", "/api/me", nil).want(200)
	f.clock = f.clock.Add(2 * time.Minute)
	f.do("GET", "/api/me", nil).fails(401, "unauthorized")
}

func TestUnknownUsersLookLikeWrongPasswords(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.login("root", "wrong").fails(401, "bad_credentials")
	f.login("nobody", password).fails(401, "bad_credentials")
	f.login("", "").fails(401, "bad_credentials")
}

func TestFailedLoginsLockTheClientForAWhile(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	for range freeAttempts {
		f.login("root", "wrong").fails(401, "bad_credentials")
	}
	r := f.login("root", password) // even the right one has to wait now
	r.fails(429, "too_many_attempts")
	wait, err := strconv.Atoi(r.Header().Get("Retry-After"))
	if err != nil || wait != 5 {
		t.Errorf("Retry-After %q", r.Header().Get("Retry-After"))
	}
	f.clock = f.clock.Add(time.Duration(wait) * time.Second)
	f.login("root", password).want(200)
	f.login("root", "wrong").fails(401, "bad_credentials") // counting starts over
	f.login("root", password).want(200)
}

func TestThrottleLimits(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	fresh := func() *guard { return &guard{ips: map[string]strikes{}, users: map[string]strikes{}} }

	t.Run("one client is locked longer and longer, up to 15 minutes", func(t *testing.T) {
		g, at, longest := fresh(), now, time.Duration(0)
		for i := range 40 {
			g.attempt("1.1.1.1", fmt.Sprint("user", i), at)
			wait := g.attempt("1.1.1.1", "another", at)
			if wait < longest {
				t.Fatalf("lock got shorter: %v after %v", wait, longest)
			}
			longest, at = max(longest, wait), at.Add(wait)
		}
		if longest != 15*time.Minute {
			t.Errorf("longest lock %v", longest)
		}
	})
	t.Run("an account is never locked for more than a minute", func(t *testing.T) {
		g := fresh()
		at := now
		for i := range 100 {
			g.attempt(fmt.Sprint("10.0.0.", i), "Root", at)
			wait := g.attempt("the owner", "root", at)
			if i >= freeAttempts && wait == 0 {
				t.Fatal("many clients can guess one account without a limit")
			}
			if wait > time.Minute {
				t.Fatalf("locked for %v", wait)
			}
			at = at.Add(wait)
		}
	})
	t.Run("parallel guesses do not slip through", func(t *testing.T) {
		g, allowed := fresh(), 0
		for range 100 { // none of them has been answered yet
			if g.attempt("1.1.1.1", "root", now) == 0 {
				allowed++
			}
		}
		if allowed != freeAttempts {
			t.Errorf("%d attempts", allowed)
		}
	})
	t.Run("failures are forgotten", func(t *testing.T) {
		g := fresh()
		for range freeAttempts - 1 {
			g.attempt("1.1.1.1", "root", now)
		}
		later := now.Add(forgetAfter + time.Second)
		g.attempt("1.1.1.1", "root", later)
		if g.attempt("1.1.1.1", "root", later) != 0 {
			t.Error("still remembers")
		}
	})
	t.Run("memory is bounded", func(t *testing.T) {
		g := fresh()
		for i := range maxTracked + 500 {
			g.attempt(fmt.Sprint(i), strings.Repeat("x", 1000)+fmt.Sprint(i), now)
		}
		if len(g.ips) > maxTracked || len(g.users) > maxTracked {
			t.Errorf("%d clients, %d accounts", len(g.ips), len(g.users))
		}
		for k := range g.users {
			if len(k) != 32 {
				t.Fatal("keys have the size of what was sent")
			}
		}
	})
}

func TestClientKeyGroupsIPv6CustomersByNetwork(t *testing.T) {
	t.Parallel()
	key := func(remote string) string { return clientKey(&http.Request{RemoteAddr: remote}) }
	if key("[2001:db8:1:2::1]:1") != key("[2001:db8:1:2:ffff::9]:2") || key("[2001:db8:1:2::1]:1") == key("[2001:db8:1:3::1]:1") {
		t.Error("IPv6 clients are not told apart by /64")
	}
	if key("192.0.2.1:1") != key("[::ffff:192.0.2.1]:2") || key("192.0.2.1:1") == key("192.0.2.2:1") {
		t.Error("IPv4 clients are not told apart by address")
	}
}

func TestForwardedForIsNotTrusted(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.do("POST", "/api/login", creds{"root", password}, func(r *http.Request) { r.Header.Set("X-Forwarded-For", "1.2.3.4") }).want(200)
	if ip := f.lastAudit().IP; ip != "192.0.2.10" {
		t.Errorf("logged as %s", ip)
	}
}

func TestStrangersCannotLockTheOwnerOut(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.login("root", password).want(200) // the owner's usual address
	owner := f.remote
	for i := range 2 * freeAttempts { // from ever new addresses
		f.remote = fmt.Sprintf("203.0.113.%d:1000", i+1)
		f.login("root", "wrong")
	}
	f.login("root", password).fails(429, "too_many_attempts")
	f.s.hashing <- struct{}{}
	f.s.hashing <- struct{}{} // and they keep the server busy
	f.remote = owner
	f.login("root", password).want(200)
	for range freeAttempts { // which is no licence to guess
		f.login("root", "wrong").fails(401, "bad_credentials")
	}
	f.login("root", password).fails(429, "too_many_attempts")
}

func TestLoginsQueueForMemory(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.s.hashing <- struct{}{}
	f.s.hashing <- struct{}{} // all slots taken
	done := make(chan *reply)
	go func() { done <- f.login("root", password) }()
	select {
	case <-done:
		t.Fatal("did not wait for a slot")
	case <-time.After(50 * time.Millisecond):
	}
	<-f.s.hashing
	(<-done).want(200)
}

func TestChangingThePasswordLogsOutEverybodyElse(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	other := f.newSession("another browser")
	change := func(current, next string) *reply {
		return f.do("POST", "/api/password", map[string]string{"current": current, "new": next})
	}
	change("wrong", "a longer password").fails(422, "current: wrong")
	change(password, "nine char").fails(422, "new: too_short")
	change(password, "رمز عبور ۱").want(204) // ten characters, more bytes

	f.do("GET", "/api/me", nil).want(200)
	mine := f.cookie
	f.cookie = other
	f.do("GET", "/api/me", nil).fails(401, "unauthorized")
	f.cookie = ""
	f.login("root", password).fails(401, "bad_credentials")
	f.login("root", "رمز عبور ۱").want(200)
	f.cookie = mine
	f.do("POST", "/api/password", `{"current":"","new":"short"}`).fails(422, "new: too_short")
}

func TestALoginCheckedBeforeAPasswordChangeStartsNoSession(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	old, err := f.Store.Admin(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetAdmin(t.Context(), "root", "$new"); err != nil {
		t.Fatal(err)
	}
	r := &call{r: &http.Request{RemoteAddr: f.remote}}
	if err := f.s.startSession(r, old, "token"); err != errBadCredentials {
		t.Errorf("err = %v", err)
	}
}

func TestAnEndedSessionCannotFinishChangingThePassword(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	session, admin, err := f.Store.Session(t.Context(), hashToken(f.cookie), f.clock.Unix())
	if err != nil {
		t.Fatal(err)
	}
	try := func() error {
		r := httptest.NewRequest("POST", "/api/password", strings.NewReader(`{"current":"`+password+`","new":"attackers choice"}`))
		r.RemoteAddr = f.remote
		return f.s.changePassword(&call{w: httptest.NewRecorder(), r: r, session: session, admin: admin})
	}
	if err := f.Store.DeleteSession(t.Context(), admin.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	if err := try(); err != errUnauthorized {
		t.Errorf("after the session was ended: %v", err)
	}
	if now, err := f.Store.Admin(t.Context(), "root"); err != nil || now.PassHash != admin.PassHash {
		t.Error("the password was changed")
	}
}

func TestSessionsCanBeListedAndEnded(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.newSession("phone")
	var v struct{ Sessions []model.Session }
	r := f.do("GET", "/api/sessions", nil).want(200)
	r.into(&v)
	if len(v.Sessions) != 2 || v.Sessions[0].Current || !v.Sessions[1].Current {
		t.Fatalf("sessions %+v", v.Sessions)
	}
	if strings.Contains(r.Body.String(), hashToken("phone")) {
		t.Error("the token hash leaked")
	}
	path := fmt.Sprintf("/api/sessions/%d", v.Sessions[0].ID)
	f.do("DELETE", path, nil).want(204)
	f.do("DELETE", path, nil).fails(404, "not_found")
	f.do("GET", "/api/me", nil).want(200)
	f.cookie = "phone"
	f.do("GET", "/api/me", nil).fails(401, "unauthorized")
}
