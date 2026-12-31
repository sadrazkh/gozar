// Package store keeps everything Gozar has to remember in one SQLite file.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"gozar/internal/model"
)

// Errors callers are expected to handle.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

// Store is safe for concurrent use.
type Store struct{ db *sql.DB }

// migrations run in order; PRAGMA user_version remembers how many have run.
// Never edit one that has shipped: append a new one.
var migrations = []string{`
CREATE TABLE settings (
	id   INTEGER PRIMARY KEY CHECK (id = 1),
	data TEXT NOT NULL CHECK (json_valid(data))
) STRICT;

CREATE TABLE admins (
	id         INTEGER PRIMARY KEY,
	username   TEXT NOT NULL UNIQUE COLLATE NOCASE CHECK (username <> ''),
	pass_hash  TEXT NOT NULL CHECK (pass_hash <> ''),
	updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE sessions (
	id         INTEGER PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	admin_id   INTEGER NOT NULL REFERENCES admins(id) ON DELETE CASCADE,
	ip         TEXT NOT NULL,
	user_agent TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_admin ON sessions(admin_id);

-- AUTOINCREMENT: caches and logs refer to domains by ID, so one is never reused.
CREATE TABLE domains (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	name        TEXT NOT NULL UNIQUE,
	mode        TEXT NOT NULL CHECK (mode IN ('proxy','cname','ns')),
	slug        TEXT NOT NULL UNIQUE CHECK (slug <> ''),
	enabled     INTEGER NOT NULL CHECK (enabled IN (0,1)),
	share_token TEXT UNIQUE CHECK (share_token <> ''),
	config      TEXT NOT NULL CHECK (json_valid(config)),
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
) STRICT;

-- Every hostname the edge serves belongs to exactly one domain.
CREATE TABLE hostnames (
	host      TEXT PRIMARY KEY,
	domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX hostnames_domain ON hostnames(domain_id);

CREATE TABLE records (
	id        INTEGER PRIMARY KEY,
	domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
	name      TEXT NOT NULL,
	type      TEXT NOT NULL CHECK (type IN ('A','AAAA','CNAME','MX','TXT','SRV','CAA','NS')),
	content   TEXT NOT NULL,
	ttl       INTEGER NOT NULL CHECK (ttl > 0),
	priority  INTEGER NOT NULL,
	proxied   INTEGER NOT NULL CHECK (proxied IN (0,1)),
	UNIQUE (domain_id, name, type, content)
) STRICT;

CREATE TABLE usage (
	domain_id    INTEGER PRIMARY KEY REFERENCES domains(id) ON DELETE CASCADE,
	anchor       INTEGER NOT NULL,
	period_start INTEGER NOT NULL,
	bytes_in     INTEGER NOT NULL CHECK (bytes_in >= 0),
	bytes_out    INTEGER NOT NULL CHECK (bytes_out >= 0),
	alert_level  INTEGER NOT NULL
) STRICT;

CREATE TABLE traffic_hourly (
	domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
	hour      INTEGER NOT NULL,
	bytes_in  INTEGER NOT NULL,
	bytes_out INTEGER NOT NULL,
	requests  INTEGER NOT NULL,
	hits      INTEGER NOT NULL,
	hit_bytes INTEGER NOT NULL,
	err4      INTEGER NOT NULL,
	err5      INTEGER NOT NULL,
	PRIMARY KEY (domain_id, hour)
) STRICT, WITHOUT ROWID;
CREATE INDEX traffic_hourly_hour ON traffic_hourly(hour);

CREATE TABLE traffic_country (
	domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
	day       INTEGER NOT NULL,
	country   TEXT NOT NULL,
	requests  INTEGER NOT NULL,
	bytes     INTEGER NOT NULL,
	PRIMARY KEY (domain_id, day, country)
) STRICT, WITHOUT ROWID;
CREATE INDEX traffic_country_day ON traffic_country(day);

CREATE TABLE dns_answers (
	domain_id INTEGER NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
	day       INTEGER NOT NULL,
	country   TEXT NOT NULL,
	edge      INTEGER NOT NULL,
	direct    INTEGER NOT NULL,
	PRIMARY KEY (domain_id, day, country)
) STRICT, WITHOUT ROWID;
CREATE INDEX dns_answers_day ON dns_answers(day);

CREATE TABLE custom_certs (
	domain_id INTEGER PRIMARY KEY REFERENCES domains(id) ON DELETE CASCADE,
	cert_pem  TEXT NOT NULL,
	key_pem   TEXT NOT NULL,
	not_after INTEGER NOT NULL
) STRICT;

CREATE TABLE audit (
	id     INTEGER PRIMARY KEY,
	at     INTEGER NOT NULL,
	actor  TEXT NOT NULL,
	ip     TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	detail TEXT NOT NULL
) STRICT;
`}

// Open opens (creating if needed) the database file at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// The file holds password hashes and private keys.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()

	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(1)", "busy_timeout(10000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database version %d is newer than this program (%d)", v, len(migrations))
	}
	for ; v < len(migrations); v++ {
		err := s.tx(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec(migrations[v]); err != nil {
				return err
			}
			_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("version %d: %w", v+1, err)
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func mapErr(err error) error {
	var se *sqlite.Error
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &se) && (se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE || se.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY):
		return ErrConflict
	case errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return ErrNotFound
	}
	return err
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- settings

// Settings returns the stored settings, or the defaults on a fresh install.
func (s *Store) Settings(ctx context.Context) (model.Settings, error) {
	out := model.DefaultSettings()
	var data string
	err := s.db.QueryRowContext(ctx, "SELECT data FROM settings WHERE id = 1").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal([]byte(data), &out)
}

// SaveSettings replaces the settings. The caller has normalized them.
func (s *Store) SaveSettings(ctx context.Context, v model.Settings) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, saveSettings, string(data))
	return err
}

const saveSettings = `INSERT INTO settings (id, data) VALUES (1, ?)
	ON CONFLICT (id) DO UPDATE SET data = excluded.data`

// ---- admins and sessions

// Admin looks an admin up by name.
func (s *Store) Admin(ctx context.Context, username string) (model.Admin, error) {
	var a model.Admin
	err := s.db.QueryRowContext(ctx, "SELECT id, username, pass_hash FROM admins WHERE username = ?", username).
		Scan(&a.ID, &a.Username, &a.PassHash)
	return a, mapErr(err)
}

// AdminCount says how many admins exist.
func (s *Store) AdminCount(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM admins").Scan(&n)
	return n, err
}

// FirstAdmin creates the admin of a fresh server together with its settings. It
// returns ErrConflict when there is an admin already.
func (s *Store) FirstAdmin(ctx context.Context, username, passHash string, set model.Settings) error {
	data, err := json.Marshal(set)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		err := affected(tx.ExecContext(ctx, `INSERT INTO admins (username, pass_hash, updated_at)
			SELECT ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM admins)`, username, passHash, time.Now().Unix()))
		if errors.Is(err, ErrNotFound) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, saveSettings, string(data))
		return err
	})
}

// SetAdmin creates the admin or replaces their password, and logs out every
// session they had.
func (s *Store) SetAdmin(ctx context.Context, username, passHash string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, `INSERT INTO admins (username, pass_hash, updated_at) VALUES (?, ?, ?)
			ON CONFLICT (username) DO UPDATE SET pass_hash = excluded.pass_hash, updated_at = excluded.updated_at
			RETURNING id`, username, passHash, time.Now().Unix()).Scan(&id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE admin_id = ?", id)
		return err
	})
}

// CreateSession stores a login and sweeps expired ones.
func (s *Store) CreateSession(ctx context.Context, v model.Session) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= ?", v.CreatedAt); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, admin_id, ip, user_agent, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`, v.TokenHash, v.AdminID, v.IP, v.UserAgent, v.CreatedAt, v.ExpiresAt)
		return mapErr(err)
	})
}

// Session resolves an unexpired login to its admin.
func (s *Store) Session(ctx context.Context, tokenHash string, now int64) (model.Session, model.Admin, error) {
	var v model.Session
	var a model.Admin
	err := s.db.QueryRowContext(ctx, `SELECT s.id, s.token_hash, s.admin_id, s.ip, s.user_agent, s.created_at, s.expires_at,
			a.id, a.username, a.pass_hash
		FROM sessions s JOIN admins a ON a.id = s.admin_id
		WHERE s.token_hash = ? AND s.expires_at > ?`, tokenHash, now).
		Scan(&v.ID, &v.TokenHash, &v.AdminID, &v.IP, &v.UserAgent, &v.CreatedAt, &v.ExpiresAt, &a.ID, &a.Username, &a.PassHash)
	return v, a, mapErr(err)
}

// Sessions lists an admin's unexpired logins, newest first.
func (s *Store) Sessions(ctx context.Context, adminID, now int64) ([]model.Session, error) {
	return collect[model.Session](s.db.QueryContext(ctx, `SELECT id, token_hash, admin_id, ip, user_agent, created_at, expires_at
		FROM sessions WHERE admin_id = ? AND expires_at > ? ORDER BY id DESC`, adminID, now))(
		func(r *sql.Rows, v *model.Session) error {
			return r.Scan(&v.ID, &v.TokenHash, &v.AdminID, &v.IP, &v.UserAgent, &v.CreatedAt, &v.ExpiresAt)
		})
}

// DeleteSession logs one session of an admin out.
func (s *Store) DeleteSession(ctx context.Context, adminID, id int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM sessions WHERE admin_id = ? AND id = ?", adminID, id))
}

// ---- domains

const domainCols = "id, name, mode, slug, enabled, coalesce(share_token, ''), config, created_at, updated_at"

func scanDomain(scan func(...any) error, d *model.Domain) error {
	var cfg string
	var id, created, updated int64
	var name, slug, token string
	var mode model.Mode
	var enabled bool
	if err := scan(&id, &name, &mode, &slug, &enabled, &token, &cfg, &created, &updated); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(cfg), d); err != nil {
		return fmt.Errorf("domain %d: %w", id, err)
	}
	d.ID, d.Name, d.Mode, d.Slug, d.Enabled, d.ShareToken, d.CreatedAt, d.UpdatedAt =
		id, name, mode, slug, enabled, token, created, updated
	return nil
}

// Domains lists every domain by name.
func (s *Store) Domains(ctx context.Context) ([]model.Domain, error) {
	return collect[model.Domain](s.db.QueryContext(ctx, "SELECT "+domainCols+" FROM domains ORDER BY name"))(
		func(r *sql.Rows, d *model.Domain) error { return scanDomain(r.Scan, d) })
}

// Domain loads one domain.
func (s *Store) Domain(ctx context.Context, id int64) (model.Domain, error) {
	var d model.Domain
	err := scanDomain(s.db.QueryRowContext(ctx, "SELECT "+domainCols+" FROM domains WHERE id = ?", id).Scan, &d)
	return d, mapErr(err)
}

// CreateDomain inserts a normalized domain and sets its ID and timestamps.
// ErrConflict means one of its hostnames is already served.
func (s *Store) CreateDomain(ctx context.Context, d *model.Domain) error {
	now := time.Now().Unix()
	d.CreatedAt, d.UpdatedAt = now, now
	cfg, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO domains (name, mode, slug, enabled, share_token, config, created_at, updated_at)
			VALUES (?, ?, ?, ?, nullif(?, ''), ?, ?, ?)`, d.Name, d.Mode, d.Slug, d.Enabled, d.ShareToken, string(cfg), now, now)
		if err != nil {
			return err
		}
		if d.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO usage (domain_id, anchor, period_start, bytes_in, bytes_out, alert_level)
			VALUES (?, ?, ?, 0, 0, 0)`, d.ID, now, now); err != nil {
			return err
		}
		return syncHosts(ctx, tx, d)
	}))
}

// UpdateDomain replaces a domain's configuration.
func (s *Store) UpdateDomain(ctx context.Context, d *model.Domain) error {
	d.UpdatedAt = time.Now().Unix()
	cfg, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, `UPDATE domains SET name = ?, mode = ?, enabled = ?, share_token = nullif(?, ''),
			config = ?, updated_at = ? WHERE id = ?`, d.Name, d.Mode, d.Enabled, d.ShareToken, string(cfg), d.UpdatedAt, d.ID)); err != nil {
			return err
		}
		return syncHosts(ctx, tx, d)
	}))
}

// DeleteDomain removes a domain with its records and statistics.
func (s *Store) DeleteDomain(ctx context.Context, id int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM domains WHERE id = ?", id))
}

// syncHosts rewrites the hostnames a domain serves: its name, its aliases and,
// in ModeNS, its proxied records.
func syncHosts(ctx context.Context, tx *sql.Tx, d *model.Domain) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM hostnames WHERE domain_id = ?", d.ID); err != nil {
		return err
	}
	hosts := d.Hosts()
	if d.Mode == model.ModeNS {
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT name FROM records WHERE domain_id = ? AND proxied = 1", d.ID)
		if err != nil {
			return err
		}
		recs, err := collect[model.Record](rows, nil)(func(r *sql.Rows, v *model.Record) error { return r.Scan(&v.Name) })
		if err != nil {
			return err
		}
		for _, r := range recs {
			hosts = append(hosts, r.FQDN(d.Name))
		}
	}
	for _, h := range hosts {
		if _, err := tx.ExecContext(ctx, "INSERT INTO hostnames (host, domain_id) VALUES (?, ?)", h, d.ID); err != nil {
			return err
		}
	}
	return nil
}

// ---- records

const recordCols = "id, domain_id, name, type, content, ttl, priority, proxied"

// Records lists the records of one domain, or of every domain when id is 0.
func (s *Store) Records(ctx context.Context, domainID int64) ([]model.Record, error) {
	return collect[model.Record](s.db.QueryContext(ctx, "SELECT "+recordCols+` FROM records WHERE ?1 = 0 OR domain_id = ?1
		ORDER BY domain_id, name <> '@', name, type, priority, id`, domainID))(
		func(r *sql.Rows, v *model.Record) error {
			return r.Scan(&v.ID, &v.DomainID, &v.Name, &v.Type, &v.Content, &v.TTL, &v.Priority, &v.Proxied)
		})
}

// SaveRecord inserts the record (ID 0) or updates it. ErrConflict means it
// duplicates another record or breaks the rule that a CNAME stands alone.
func (s *Store) SaveRecord(ctx context.Context, d *model.Domain, r *model.Record) error {
	r.DomainID = d.ID
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		var clash int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM records
			WHERE domain_id = ? AND name = ? AND id <> ? AND (type = 'CNAME' OR ? = 'CNAME')`,
			d.ID, r.Name, r.ID, r.Type).Scan(&clash)
		if err != nil {
			return err
		}
		if clash > 0 {
			return ErrConflict
		}
		if r.ID == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO records (domain_id, name, type, content, ttl, priority, proxied)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, d.ID, r.Name, r.Type, r.Content, r.TTL, r.Priority, r.Proxied)
			if err != nil {
				return err
			}
			if r.ID, err = res.LastInsertId(); err != nil {
				return err
			}
		} else if err := affected(tx.ExecContext(ctx, `UPDATE records SET name = ?, type = ?, content = ?, ttl = ?, priority = ?, proxied = ?
			WHERE id = ? AND domain_id = ?`, r.Name, r.Type, r.Content, r.TTL, r.Priority, r.Proxied, r.ID, d.ID)); err != nil {
			return err
		}
		return syncHosts(ctx, tx, d)
	}))
}

// DeleteRecord removes one record of a domain.
func (s *Store) DeleteRecord(ctx context.Context, d *model.Domain, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := affected(tx.ExecContext(ctx, "DELETE FROM records WHERE id = ? AND domain_id = ?", id, d.ID)); err != nil {
			return err
		}
		return syncHosts(ctx, tx, d)
	})
}

// ---- certificates

// CustomCerts lists the uploaded certificates.
func (s *Store) CustomCerts(ctx context.Context) ([]model.CustomCert, error) {
	return collect[model.CustomCert](s.db.QueryContext(ctx, "SELECT domain_id, cert_pem, key_pem, not_after FROM custom_certs"))(
		func(r *sql.Rows, v *model.CustomCert) error {
			return r.Scan(&v.DomainID, &v.CertPEM, &v.KeyPEM, &v.NotAfter)
		})
}

// SaveCustomCert stores the certificate of a domain.
func (s *Store) SaveCustomCert(ctx context.Context, c model.CustomCert) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO custom_certs (domain_id, cert_pem, key_pem, not_after) VALUES (?, ?, ?, ?)
		ON CONFLICT (domain_id) DO UPDATE SET cert_pem = excluded.cert_pem, key_pem = excluded.key_pem, not_after = excluded.not_after`,
		c.DomainID, c.CertPEM, c.KeyPEM, c.NotAfter)
	return mapErr(err)
}

// DeleteCustomCert forgets the certificate of a domain.
func (s *Store) DeleteCustomCert(ctx context.Context, domainID int64) error {
	return affected(s.db.ExecContext(ctx, "DELETE FROM custom_certs WHERE domain_id = ?", domainID))
}

// ---- audit

// Audit appends an admin action, keeping the last 10,000.
func (s *Store) Audit(ctx context.Context, e model.AuditEntry) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO audit (at, actor, ip, action, target, detail) VALUES (?, ?, ?, ?, ?, ?)",
			e.At, e.Actor, e.IP, e.Action, e.Target, e.Detail); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM audit WHERE id <= (SELECT max(id) FROM audit) - 10000")
		return err
	})
}

// AuditLog returns entries older than before (0 = newest), newest first.
func (s *Store) AuditLog(ctx context.Context, before int64, limit int) ([]model.AuditEntry, error) {
	return collect[model.AuditEntry](s.db.QueryContext(ctx, `SELECT id, at, actor, ip, action, target, detail FROM audit
		WHERE ?1 = 0 OR id < ?1 ORDER BY id DESC LIMIT ?2`, before, limit))(
		func(r *sql.Rows, v *model.AuditEntry) error {
			return r.Scan(&v.ID, &v.At, &v.Actor, &v.IP, &v.Action, &v.Target, &v.Detail)
		})
}

// ---- backup

// Backup writes a consistent copy of the database to path, which must not
// exist yet. Restoring means putting that file in place of gozar.db.
func (s *Store) Backup(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", path)
	return err
}

// ---- helpers

// collect scans all rows. It returns a non-nil slice, so JSON shows [].
func collect[T any](rows *sql.Rows, err error) func(func(*sql.Rows, *T) error) ([]T, error) {
	return func(scan func(*sql.Rows, *T) error) ([]T, error) {
		out := []T{}
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var v T
			if err := scan(rows, &v); err != nil {
				return out, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}
}
