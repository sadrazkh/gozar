package store

import (
	"context"
	"database/sql"
	"errors"

	"gozar/internal/model"
)

// Usages returns the current quota period of every domain.
func (s *Store) Usages(ctx context.Context) (map[int64]model.Usage, error) {
	list, err := collect[model.Usage](s.db.QueryContext(ctx, "SELECT domain_id, anchor, period_start, bytes_in, bytes_out, alert_level FROM usage"))(
		func(r *sql.Rows, u *model.Usage) error {
			return r.Scan(&u.DomainID, &u.Anchor, &u.PeriodStart, &u.BytesIn, &u.BytesOut, &u.AlertLevel)
		})
	out := make(map[int64]model.Usage, len(list))
	for _, u := range list {
		out[u.DomainID] = u
	}
	return out, err
}

// Flush adds the deltas to the statistics and stores the usage counters, all
// or nothing: after an error the caller still owns the whole batch. Deltas of
// domains deleted in the meantime are dropped.
func (s *Store) Flush(ctx context.Context, batch []model.TrafficDelta) error {
	if len(batch) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, d := range batch {
			err := tx.QueryRowContext(ctx, `UPDATE usage SET anchor = ?, period_start = ?, bytes_in = ?, bytes_out = ?, alert_level = ?
				WHERE domain_id = ? RETURNING 1`, d.Usage.Anchor, d.Usage.PeriodStart, d.Usage.BytesIn, d.Usage.BytesOut,
				d.Usage.AlertLevel, d.DomainID).Scan(new(int))
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			h := d.Hour
			if h.BytesIn|h.BytesOut|h.Requests != 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_hourly (domain_id, hour, bytes_in, bytes_out, requests, hits, hit_bytes, err4, err5)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT (domain_id, hour) DO UPDATE SET
						bytes_in = bytes_in + excluded.bytes_in, bytes_out = bytes_out + excluded.bytes_out,
						requests = requests + excluded.requests, hits = hits + excluded.hits,
						hit_bytes = hit_bytes + excluded.hit_bytes,
						err4 = err4 + excluded.err4, err5 = err5 + excluded.err5`,
					d.DomainID, h.At, h.BytesIn, h.BytesOut, h.Requests, h.Hits, h.HitBytes, h.Err4xx, h.Err5xx); err != nil {
					return err
				}
			}
			for _, c := range d.Countries {
				if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_country (domain_id, day, country, requests, bytes) VALUES (?, ?, ?, ?, ?)
					ON CONFLICT (domain_id, day, country) DO UPDATE SET
						requests = requests + excluded.requests, bytes = bytes + excluded.bytes`,
					d.DomainID, d.Day, c.Country, c.Requests, c.Bytes); err != nil {
					return err
				}
			}
			for _, c := range d.DNS {
				if _, err := tx.ExecContext(ctx, `INSERT INTO dns_answers (domain_id, day, country, edge, direct) VALUES (?, ?, ?, ?, ?)
					ON CONFLICT (domain_id, day, country) DO UPDATE SET
						edge = edge + excluded.edge, direct = direct + excluded.direct`,
					d.DomainID, d.Day, c.Country, c.Edge, c.Direct); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Series returns traffic in [from, to) grouped into buckets of step seconds
// (a multiple of 3600), oldest first, without filling gaps. offset shifts the
// bucket borders, e.g. to local midnight. domainID 0 means all domains.
func (s *Store) Series(ctx context.Context, domainID, from, to, step, offset int64) ([]model.HourPoint, error) {
	return collect[model.HourPoint](s.db.QueryContext(ctx, `SELECT (hour + ?5) / ?4 * ?4 - ?5 AS b,
			sum(bytes_in), sum(bytes_out), sum(requests), sum(hits), sum(hit_bytes), sum(err4), sum(err5)
		FROM traffic_hourly WHERE hour >= ?2 AND hour < ?3 AND (?1 = 0 OR domain_id = ?1)
		GROUP BY b ORDER BY b`, domainID, from, to, step, offset))(
		func(r *sql.Rows, p *model.HourPoint) error {
			return r.Scan(&p.At, &p.BytesIn, &p.BytesOut, &p.Requests, &p.Hits, &p.HitBytes, &p.Err4xx, &p.Err5xx)
		})
}

// Countries returns traffic per country in days [from, to), largest first.
func (s *Store) Countries(ctx context.Context, domainID, from, to int64) ([]model.CountryPoint, error) {
	return collect[model.CountryPoint](s.db.QueryContext(ctx, `SELECT country, sum(requests), sum(bytes) FROM traffic_country
		WHERE day >= ?2 AND day < ?3 AND (?1 = 0 OR domain_id = ?1)
		GROUP BY country ORDER BY 3 DESC, 1`, domainID, from, to))(
		func(r *sql.Rows, p *model.CountryPoint) error { return r.Scan(&p.Country, &p.Requests, &p.Bytes) })
}

// DNSAnswers returns DNS answers per country in days [from, to).
func (s *Store) DNSAnswers(ctx context.Context, domainID, from, to int64) ([]model.DNSPoint, error) {
	return collect[model.DNSPoint](s.db.QueryContext(ctx, `SELECT country, sum(edge), sum(direct) FROM dns_answers
		WHERE day >= ?2 AND day < ?3 AND (?1 = 0 OR domain_id = ?1)
		GROUP BY country ORDER BY sum(edge) + sum(direct) DESC, 1`, domainID, from, to))(
		func(r *sql.Rows, p *model.DNSPoint) error { return r.Scan(&p.Country, &p.Edge, &p.Direct) })
}

// TopDomains returns the busiest domains in [from, to).
func (s *Store) TopDomains(ctx context.Context, from, to int64, limit int) ([]model.DomainTotal, error) {
	return collect[model.DomainTotal](s.db.QueryContext(ctx, `SELECT d.id, d.name, sum(t.bytes_in + t.bytes_out), sum(t.requests)
		FROM traffic_hourly t JOIN domains d ON d.id = t.domain_id
		WHERE t.hour >= ? AND t.hour < ? GROUP BY d.id ORDER BY 3 DESC LIMIT ?`, from, to, limit))(
		func(r *sql.Rows, p *model.DomainTotal) error {
			return r.Scan(&p.DomainID, &p.Name, &p.Bytes, &p.Requests)
		})
}

// DomainTraffic returns the traffic of each domain in [from, to), by domain ID.
func (s *Store) DomainTraffic(ctx context.Context, from, to int64) (map[int64]model.HourPoint, error) {
	out := map[int64]model.HourPoint{}
	_, err := collect[struct{}](s.db.QueryContext(ctx, `SELECT domain_id, sum(bytes_in), sum(bytes_out), sum(requests), sum(hits), sum(hit_bytes), sum(err4), sum(err5)
		FROM traffic_hourly WHERE hour >= ? AND hour < ? GROUP BY domain_id`, from, to))(
		func(r *sql.Rows, _ *struct{}) error {
			var id int64
			var p model.HourPoint
			err := r.Scan(&id, &p.BytesIn, &p.BytesOut, &p.Requests, &p.Hits, &p.HitBytes, &p.Err4xx, &p.Err5xx)
			out[id] = p
			return err
		})
	return out, err
}

// DomainAnswers returns the DNS answers for each domain in days [from, to), by
// domain ID.
func (s *Store) DomainAnswers(ctx context.Context, from, to int64) (map[int64]model.DNSPoint, error) {
	out := map[int64]model.DNSPoint{}
	_, err := collect[struct{}](s.db.QueryContext(ctx, `SELECT domain_id, sum(edge), sum(direct) FROM dns_answers
		WHERE day >= ? AND day < ? GROUP BY domain_id`, from, to))(
		func(r *sql.Rows, _ *struct{}) error {
			var id int64
			var p model.DNSPoint
			err := r.Scan(&id, &p.Edge, &p.Direct)
			out[id] = p
			return err
		})
	return out, err
}

// Prune deletes statistics older than before.
func (s *Store) Prune(ctx context.Context, before int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			"DELETE FROM traffic_hourly WHERE hour < ?",
			"DELETE FROM traffic_country WHERE day < ?",
			"DELETE FROM dns_answers WHERE day < ?",
		} {
			if _, err := tx.ExecContext(ctx, q, before); err != nil {
				return err
			}
		}
		return nil
	})
}
