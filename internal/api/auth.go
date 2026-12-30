package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"gozar/internal/model"
	"gozar/internal/store"
)

const (
	cookieName  = "gozar_session"
	sessionLife = 7 * 24 * time.Hour
	minPassword = 10

	// OWASP's second choice for argon2id: strong enough, and light enough for
	// a server with 1 GB of memory.
	argonMemory  = 19 * 1024 // KiB
	argonTime    = 2
	argonThreads = 1

	// Each hash needs argonMemory, so a flood of logins has to queue.
	maxHashing  = 2 // and one more for clients the admin has logged in from
	hashingWait = 10 * time.Second
)

// ---- passwords

// HashPassword returns an argon2id hash as a PHC string.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, 32)
	b64 := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version,
		argonMemory, argonTime, argonThreads, b64(salt), b64(key)), nil
}

// CheckPassword reports whether pw belongs to hash. Anything that is not a
// valid hash matches no password.
func CheckPassword(hash, pw string) bool {
	f := strings.Split(hash, "$")
	if len(f) != 6 || f[1] != "argon2id" || f[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false
	}
	var memory, passes uint32
	var threads uint8
	if _, err := fmt.Sscanf(f[3], "m=%d,t=%d,p=%d", &memory, &passes, &threads); err != nil || passes < 1 || threads < 1 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(f[4])
	want, err2 := base64.RawStdEncoding.DecodeString(f[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, passes, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// decoyHash is what a login with an unknown name is checked against, so it
// takes as long as one with a wrong password.
var decoyHash = sync.OnceValues(func() (string, error) { return HashPassword(rand.Text()) })

// verify checks a password and charges the attempt to the client and to the
// account. Known clients are charged on their own and do not queue with
// strangers: otherwise anybody could keep the owner out by failing on purpose
// from many addresses.
func (s *server) verify(c *call, username, hash, pw string, known bool) (ok bool, err error) {
	client, account := clientKey(c.r), username
	if known {
		account = ""
	}
	if wait := s.guard.attempt(client, account, s.now()); wait > 0 {
		return false, tooMany(wait)
	}
	if err := s.withHashSlot(c.ctx(), known, func() { ok = CheckPassword(hash, pw) }); err != nil {
		return false, err
	}
	if ok {
		s.guard.forgive(client, username)
	} else {
		s.Log.Warn("wrong panel password", "ip", clientIP(c.r))
	}
	return ok, nil
}

// knownClient reports whether the admin has a session from the caller's network.
func (s *server) knownClient(c *call, adminID int64) (bool, error) {
	if adminID == 0 {
		return false, nil
	}
	list, err := s.Engine.Store.Sessions(c.ctx(), adminID, s.now().Unix())
	if err != nil {
		return false, err
	}
	here := clientKey(c.r)
	return slices.ContainsFunc(list, func(v model.Session) bool {
		ip, err := netip.ParseAddr(v.IP)
		return err == nil && networkKey(ip) == here
	}), nil
}

// withHashSlot runs fn once a hashing slot is free.
func (s *server) withHashSlot(ctx context.Context, known bool, fn func()) error {
	slots := s.hashing
	if known {
		slots = s.hashingKnown
	}
	ctx, cancel := context.WithTimeout(ctx, hashingWait)
	defer cancel()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
		fn()
		return nil
	case <-ctx.Done():
		return tooMany(hashingWait)
	}
}

// ---- login throttling

const (
	freeAttempts = 5 // the fifth failure in a row locks
	lockBase     = 5 * time.Second
	maxClient    = 15 * time.Minute
	// Kept short, or anybody could keep the owner out by failing on purpose.
	// Somebody trying that from one address is stopped by maxClient.
	maxAccount  = time.Minute
	forgetAfter = 15 * time.Minute
	maxTracked  = 10_000 // of each kind
)

// strikes counts the login failures of one client or account.
type strikes struct {
	n     int
	until time.Time // locked until then; also when the last failure happened
}

type guard struct {
	mu         sync.Mutex
	ips, users map[string]strikes
}

// attempt returns how long the caller is still locked out, or 0 and counts a
// failure; with username "" only for the client. Counting it before the password is checked keeps parallel requests
// from slipping through; forgive takes it back.
func (g *guard) attempt(client, username string, now time.Time) time.Duration {
	account := accountKey(username)
	g.mu.Lock()
	defer g.mu.Unlock()
	if wait := max(g.ips[client].until.Sub(now), g.users[account].until.Sub(now)); wait > 0 {
		return wait
	}
	strike(g.ips, client, now, maxClient)
	if username != "" {
		strike(g.users, account, now, maxAccount)
	}
	return 0
}

func (g *guard) forgive(client, username string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.ips, client)
	delete(g.users, accountKey(username))
}

// accountKey folds case like the store does and has a fixed size, whatever is
// sent as a username.
func accountKey(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(username)))
	return string(sum[:])
}

func strike(m map[string]strikes, key string, now time.Time, longest time.Duration) {
	v, known := m[key]
	if now.Sub(v.until) > forgetAfter {
		v.n = 0
	}
	v.n++
	v.until = now
	if over := v.n - freeAttempts; over >= 0 {
		v.until = now.Add(min(lockBase<<min(over, 20), longest))
	}
	if !known && len(m) >= maxTracked {
		makeRoom(m, now)
	}
	m[key] = v
}

// makeRoom drops everything that would be forgotten anyway, and if that is not
// enough, any one entry.
func makeRoom(m map[string]strikes, now time.Time) {
	for k, v := range m {
		if now.Sub(v.until) > forgetAfter {
			delete(m, k)
		}
	}
	for k := range m {
		if len(m) < maxTracked {
			return
		}
		delete(m, k)
	}
}

// ---- sessions

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken(bytes int) string {
	b := make([]byte, bytes)
	rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *server) setCookie(c *call, value string, maxAge int) {
	http.SetCookie(c.w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: c.r.TLS != nil, SameSite: http.SameSiteStrictMode})
}

// authenticated lets only calls with a valid session through.
func (s *server) authenticated(next handler) handler {
	return func(c *call) error {
		cookie, err := c.r.Cookie(cookieName)
		if err != nil {
			return errUnauthorized
		}
		s.sessions.RLock()
		c.session, c.admin, err = s.Engine.Store.Session(c.ctx(), hashToken(cookie.Value), s.now().Unix())
		s.sessions.RUnlock()
		if errors.Is(err, store.ErrNotFound) {
			return errUnauthorized
		}
		if err != nil {
			return err
		}
		return next(c)
	}
}

func (s *server) login(c *call) error {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	decoy, err := decoyHash()
	if err != nil {
		return err
	}
	admin, err := s.Engine.Store.Admin(c.ctx(), in.Username)
	if errors.Is(err, store.ErrNotFound) {
		admin.PassHash = decoy
	} else if err != nil {
		return err
	}
	known, err := s.knownClient(c, admin.ID)
	if err != nil {
		return err
	}
	ok, err := s.verify(c, in.Username, admin.PassHash, in.Password, known)
	if err != nil {
		return err
	}
	if !ok || admin.ID == 0 {
		return errBadCredentials
	}
	token := randomToken(32)
	if err := s.startSession(c, admin, token); err != nil {
		return err
	}
	c.admin = admin
	if err := s.audit(c.ctx(), c, entry{"session.login", admin.Username, ""}); err != nil {
		return err
	}
	s.setCookie(c, token, int(sessionLife/time.Second))
	return s.me(c)
}

func (s *server) startSession(c *call, admin model.Admin, token string) error {
	s.sessions.Lock()
	defer s.sessions.Unlock()
	// The password may have been changed, ending all sessions, since it was checked.
	current, err := s.Engine.Store.Admin(c.ctx(), admin.Username)
	if err != nil {
		return err
	}
	if current.PassHash != admin.PassHash {
		return errBadCredentials
	}
	now := s.now()
	agent := c.r.UserAgent()
	return s.Engine.Store.CreateSession(c.ctx(), model.Session{AdminID: admin.ID, TokenHash: hashToken(token),
		IP: clientIP(c.r).String(), UserAgent: strings.ToValidUTF8(agent[:min(len(agent), 300)], ""),
		CreatedAt: now.Unix(), ExpiresAt: now.Add(sessionLife).Unix()})
}

func (s *server) logout(c *call) error {
	err := s.Engine.Store.DeleteSession(c.ctx(), c.admin.ID, c.session.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.setCookie(c, "", -1)
	return c.noContent()
}

type setupView struct {
	EdgeIPv4 bool `json:"edge_ipv4"`
	EdgeZone bool `json:"edge_zone"`
	Geo      bool `json:"geo"`
	Domains  bool `json:"domains"`
}

type meView struct {
	Username    string    `json:"username"`
	Version     string    `json:"version"`
	BrandName   string    `json:"brand_name"`
	DefaultLang string    `json:"default_lang"`
	Setup       setupView `json:"setup"`
}

func (s *server) me(c *call) error {
	snap := s.Engine.Snapshot()
	set := &snap.Settings
	return c.json(http.StatusOK, meView{Username: c.admin.Username, Version: s.Version,
		BrandName: set.BrandName, DefaultLang: set.DefaultLang,
		Setup: setupView{EdgeIPv4: set.EdgeIPv4 != "", EdgeZone: set.EdgeZone != "",
			Geo: s.Geo.Info().Loaded, Domains: len(snap.Domains) > 0}})
}

func (s *server) changePassword(c *call) error {
	var in struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := c.decode(&in); err != nil {
		return err
	}
	if utf8.RuneCountInString(in.New) < minPassword {
		return invalid("new", "too_short")
	}
	ok, err := s.verify(c, c.admin.Username, c.admin.PassHash, in.Current, true)
	if err != nil {
		return err
	}
	if !ok {
		return invalid("current", "wrong")
	}
	var hash string
	if slotErr := s.withHashSlot(c.ctx(), true, func() { hash, err = HashPassword(in.New) }); slotErr != nil {
		return slotErr
	}
	if err != nil {
		return err
	}
	err = s.change(c, func(ctx context.Context) (entry, error) {
		// SetAdmin ends every session. Nobody may look until the caller's own is
		// back, or their other requests in flight would log them out.
		s.sessions.Lock()
		defer s.sessions.Unlock()
		// This session may have been ended, or the password changed, since
		// the call was let in. A stolen session must not win that race.
		_, admin, err := s.Engine.Store.Session(ctx, c.session.TokenHash, s.now().Unix())
		if errors.Is(err, store.ErrNotFound) || (err == nil && admin.PassHash != c.admin.PassHash) {
			return entry{}, errUnauthorized
		}
		if err != nil {
			return entry{}, err
		}
		if err := s.Engine.Store.SetAdmin(ctx, c.admin.Username, hash); err != nil {
			return entry{}, err
		}
		return entry{"password.change", c.admin.Username, ""}, s.Engine.Store.CreateSession(ctx, c.session)
	})
	if err != nil {
		return err
	}
	return c.noContent()
}

func (s *server) listSessions(c *call) error {
	list, err := s.Engine.Store.Sessions(c.ctx(), c.admin.ID, s.now().Unix())
	if err != nil {
		return err
	}
	for i := range list {
		list[i].Current = list[i].ID == c.session.ID
	}
	return c.json(http.StatusOK, map[string]any{"sessions": list})
}

func (s *server) deleteSession(c *call) error {
	id, err := c.id("id")
	if err != nil {
		return err
	}
	if err := s.Engine.Store.DeleteSession(c.ctx(), c.admin.ID, id); err != nil {
		return err
	}
	if err := s.audit(c.ctx(), c, entry{"session.revoke", c.admin.Username, ""}); err != nil {
		return err
	}
	return c.noContent()
}
