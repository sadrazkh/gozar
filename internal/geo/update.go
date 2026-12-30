package geo

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	monthVar      = "{YYYY-MM}"
	maxAge        = 35 * 24 * time.Hour // monthly databases, with some slack
	checkEvery    = 24 * time.Hour
	updateTimeout = 10 * time.Minute
)

var errTooBig = errors.New("the database is too big")

// SetSource sets where Update downloads from and whether Run does so by
// itself.
func (db *DB) SetSource(url string, auto bool) {
	db.mu.Lock()
	changed := db.source != url || db.auto != auto
	db.source, db.auto = url, auto
	db.mu.Unlock()
	if changed {
		select {
		case db.wake <- struct{}{}:
		default:
		}
	}
}

// Run keeps the database fresh until ctx ends.
func (db *DB) Run(ctx context.Context) {
	retry := db.retryMin
	for {
		wait := checkEvery
		if db.due() {
			err := db.Update(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				wait = retry
				retry = min(retry*2, db.retryMax)
				db.log.Warn("geo database update failed", "err", err, "retry_in", wait)
			default:
				retry = db.retryMin
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-db.wake:
			retry = db.retryMin
		case <-time.After(wait):
		}
	}
}

func (db *DB) due() bool {
	db.mu.Lock()
	auto := db.auto
	db.mu.Unlock()
	r := db.reader.Load()
	return auto && (r == nil || db.now().Sub(r.Metadata.BuildTime()) > maxAge)
}

// flight is a download in progress that every caller of Update waits for.
type flight struct {
	done chan struct{}
	err  error // set before done is closed
}

// Update downloads the database and swaps it in. A failed or broken download
// leaves the current one in place. Calls during a download join it, and a
// caller that gives up does not cancel it.
func (db *DB) Update(ctx context.Context) error {
	db.mu.Lock()
	f := db.flight
	if f == nil {
		f = &flight{done: make(chan struct{})}
		db.flight = f
		go db.fly(f, db.source)
	}
	db.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (db *DB) fly(f *flight, source string) {
	ctx, cancel := context.WithTimeout(context.Background(), updateTimeout)
	defer cancel()
	f.err = db.replace(ctx, source)

	db.mu.Lock()
	db.flight = nil
	db.checkedAt = db.now().Unix()
	db.lastErr = ""
	if f.err != nil {
		db.lastErr = f.err.Error()
	}
	db.mu.Unlock()
	close(f.done)
}

func (db *DB) replace(ctx context.Context, source string) error {
	tmp := db.path + ".tmp"
	defer os.Remove(tmp)
	if err := db.download(ctx, source, tmp); err != nil {
		return err
	}
	r, err := load(tmp)
	if err != nil {
		return fmt.Errorf("downloaded database: %w", err)
	}
	if err := os.Rename(tmp, db.path); err != nil {
		return err
	}
	db.reader.Store(r)
	db.log.Info("geo database updated", "type", r.Metadata.DatabaseType, "built", r.Metadata.BuildTime().UTC().Format(time.DateOnly))
	return nil
}

// download writes the decompressed database to path.
func (db *DB) download(ctx context.Context, source, path string) error {
	body, err := db.get(ctx, source)
	if err != nil {
		return err
	}
	defer body.Close()

	in := bufio.NewReader(&capped{r: body, left: db.maxDownload})
	var plain io.Reader = in
	if magic, _ := in.Peek(2); string(magic) == "\x1f\x8b" {
		zr, err := gzip.NewReader(in)
		if err != nil {
			return err
		}
		plain = zr
	}

	out, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, &capped{r: plain, left: db.maxSize})
	return errors.Join(err, out.Sync(), out.Close())
}

// get requests this month's database, or last month's when the new one is not
// out yet.
func (db *DB) get(ctx context.Context, source string) (io.ReadCloser, error) {
	now := db.now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	resp, err := db.request(ctx, source, month)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound && strings.Contains(source, monthVar) {
		resp.Body.Close()
		if resp, err = db.request(ctx, source, month.AddDate(0, -1, 0)); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("the download server answered %s", resp.Status)
	}
	return resp.Body, nil
}

func (db *DB) request(ctx context.Context, source string, month time.Time) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.ReplaceAll(source, monthVar, month.Format("2006-01")), nil)
	if err == nil {
		var resp *http.Response
		if resp, err = db.client.Do(req); err == nil {
			return resp, nil
		}
	}
	// url.Error quotes the URL, which may contain a licence key.
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return nil, fmt.Errorf("download: %w", err)
}

// capped fails after too many bytes, where io.LimitReader would pretend that
// the input has ended.
type capped struct {
	r    io.Reader
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, errTooBig
	}
	return n, err
}
