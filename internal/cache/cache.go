// Package cache is the edge's shared HTTP cache: response bodies on disk,
// bounded in bytes, least recently used out first.
//
// It is conservative on purpose. Serving one visitor's page to another is worse
// than not caching at all, so whatever is not clearly public is not stored (see
// policy.go).
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gozar/internal/model"
)

const (
	// maxEntries bounds the memory of the index when a cache of many gigabytes
	// fills up with tiny files.
	maxEntries   = 200_000
	maxObject    = 512 << 20
	maxURL       = 2048
	maxMeta      = 1 << 20
	warnInterval = time.Minute
)

type key [sha256.Size]byte

// Cache is safe for concurrent use. It stores nothing until SetMax is called.
type Cache struct {
	dir string
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex
	max     int64
	bytes   int64 // on disk, including objects still being stored
	seq     uint64
	lru     *list.List // of *entry, most recently used first
	domains map[int64]map[key]*entry
	fills   map[key]*Fill
	trash   []string // files to delete after unlocking
	warned  time.Time
}

type entry struct {
	key     key
	domain  int64
	path    string // as the visitor means it, i.e. unescaped
	file    string
	size    int64
	expires time.Time
	shared  bool // may answer requests that carry cookies
	refs    int  // readers; the file outlives eviction until they are done
	dead    bool
	el      *list.Element
}

// Site is what a request's cache key and rules depend on beyond the request.
type Site struct {
	Domain int64
	Scheme string // the visitor's
	Host   string // normalized
	TTL    time.Duration
}

// New opens the cache in dir. Objects of an earlier run are dropped: that is
// always correct, and scanning a large cache would delay the start.
func New(dir string, log *slog.Logger) (*Cache, error) {
	objects := filepath.Join(dir, "objects")
	if _, err := os.Stat(objects); err == nil {
		old := filepath.Join(dir, "old-"+strconv.FormatInt(time.Now().UnixNano(), 36))
		if err := os.Rename(objects, old); err != nil {
			return nil, fmt.Errorf("clearing the cache: %w", err)
		}
	}
	if err := os.MkdirAll(objects, 0o700); err != nil {
		return nil, fmt.Errorf("creating the cache directory: %w", err)
	}
	if olds, _ := filepath.Glob(filepath.Join(dir, "old-*")); len(olds) > 0 {
		go func() {
			for _, d := range olds {
				if err := os.RemoveAll(d); err != nil {
					log.Warn("deleting an old cache directory failed", "dir", d, "err", err)
				}
			}
		}()
	}
	return &Cache{dir: objects, log: log, now: time.Now, lru: list.New(),
		domains: map[int64]map[key]*entry{}, fills: map[key]*Fill{}}, nil
}

// SetMax changes the size limit and evicts down to it. 0 turns the cache off.
func (c *Cache) SetMax(bytes int64) {
	c.mu.Lock()
	defer c.unlock()
	c.max = max(bytes, 0)
	c.makeRoom(0)
}

// Stats implements ports.Cache.
func (c *Cache) Stats() model.CacheStats {
	c.mu.Lock()
	defer c.unlock()
	return model.CacheStats{Entries: int64(c.lru.Len()), Bytes: c.bytes, MaxByte: c.max}
}

// Purge implements ports.Cache. Responses that were requested from the origin
// before the purge and are still arriving will not be stored either.
func (c *Cache) Purge(domainID int64, path string) int {
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	unescaped, err := url.PathUnescape(path)
	if err != nil {
		unescaped = path
	}
	match := func(p string) bool { return strings.HasPrefix(p, path) || strings.HasPrefix(p, unescaped) }

	c.mu.Lock()
	defer c.unlock()
	n := 0
	for _, e := range c.domains[domainID] {
		if match(e.path) {
			c.remove(e)
			n++
		}
	}
	for k, f := range c.fills {
		if f.site.Domain == domainID && match(f.path) {
			f.dead = true
			delete(c.fills, k)
		}
	}
	return n
}

// unlock also deletes the files dropped while c was locked, so that nobody
// waits for the disk.
func (c *Cache) unlock() {
	trash := c.trash
	c.trash = nil
	c.mu.Unlock()
	for _, f := range trash {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.warn("deleting a cached file failed", err)
		}
	}
}

// warn logs disk trouble, which tends to hit every request at once.
func (c *Cache) warn(msg string, err error) {
	c.mu.Lock()
	quiet := c.now().Sub(c.warned) < warnInterval
	if !quiet {
		c.warned = c.now()
	}
	c.mu.Unlock()
	if !quiet {
		c.log.Warn(msg, "err", err)
	}
}

// remove takes e out of the index. c.mu is held.
func (c *Cache) remove(e *entry) {
	if e.dead {
		return
	}
	e.dead = true
	c.lru.Remove(e.el)
	delete(c.domains[e.domain], e.key)
	if len(c.domains[e.domain]) == 0 {
		delete(c.domains, e.domain)
	}
	if e.refs == 0 {
		c.drop(e.file, e.size)
	}
}

func (c *Cache) drop(file string, size int64) {
	c.bytes -= size
	c.trash = append(c.trash, file)
}

// makeRoom evicts until n more bytes fit and reports whether they do. c.mu is
// held.
func (c *Cache) makeRoom(n int64) bool {
	for c.bytes+n > c.max || c.lru.Len() > maxEntries {
		last := c.lru.Back()
		if last == nil {
			return false
		}
		c.remove(last.Value.(*entry))
	}
	return true
}

func (c *Cache) release(e *entry) {
	c.mu.Lock()
	defer c.unlock()
	if e.refs--; e.refs == 0 && e.dead {
		c.drop(e.file, e.size)
	}
}

// acquire returns a fresh entry that the caller must release, or nil.
func (c *Cache) acquire(domain int64, k key, cookies bool) *entry {
	c.mu.Lock()
	defer c.unlock()
	e := c.domains[domain][k]
	switch {
	case e == nil:
		return nil
	case !c.now().Before(e.expires):
		c.remove(e)
		return nil
	case cookies && !e.shared:
		return nil
	}
	c.lru.MoveToFront(e.el)
	e.refs++
	return e
}

// Lookup finds the answer to r. It returns either the stored object, or a Fill
// that may store what the origin answers, or neither when the request must not
// touch the cache. Call it before asking the origin, serve the Object, and
// always Close the Fill.
func (c *Cache) Lookup(s Site, r *http.Request) (*Object, *Fill) {
	if !cacheable(r) {
		return nil, nil
	}
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	codings := acceptedCodings(r.Header)
	k := key(sha256.Sum256([]byte(strings.Join([]string{strconv.FormatInt(s.Domain, 10), s.Scheme, s.Host,
		path, r.URL.RawQuery, codings}, "\x00"))))
	cookies := len(r.Header["Cookie"]) > 0

	if e := c.acquire(s.Domain, k, cookies); e != nil {
		o, err := c.open(e)
		if err == nil {
			return o, nil
		}
		c.warn("reading a cached file failed", err)
		c.mu.Lock()
		c.remove(e)
		c.unlock()
		c.release(e)
	}
	if r.Method != http.MethodGet || len(r.Header["Range"]) > 0 {
		return nil, nil
	}

	f := &Fill{c: c, site: s, key: k, path: r.URL.Path, codings: codings, cookies: cookies}
	c.mu.Lock()
	defer c.unlock()
	if c.max == 0 {
		return nil, nil
	}
	// Only the first of several simultaneous misses writes. The others go to
	// the origin on their own rather than wait for a response that may turn
	// out to be slow or private.
	if c.fills[k] == nil {
		c.fills[k] = f
		f.owner = true
	}
	return nil, f
}

// ---- storing

// Fill stores one response while it passes through to the visitor.
type Fill struct {
	c       *Cache
	site    Site
	key     key
	path    string
	codings string
	cookies bool
	owner   bool

	dead bool // purged or given up; guarded by c.mu
	size int64
	file *os.File // nil until Store, and again once settled
	want int64    // Content-Length, -1 if unknown
	e    *entry
}

// Store decides whether res may be stored. If so it returns true and wraps
// res.Body so that a completely read body ends up in the cache.
func (f *Fill) Store(res *http.Response) bool {
	ttl, shared, ok := f.judge(res)
	if !ok {
		f.Close()
		return false
	}
	if !f.owner {
		return true
	}
	if err := f.start(res, ttl, shared); err != nil {
		f.c.warn("storing a response failed", err)
		f.Close()
		return true
	}
	res.Body = &tee{src: res.Body, f: f}
	return true
}

type meta struct {
	Status int
	Header http.Header
	Born   int64 // unix seconds, for the Age header
}

func (f *Fill) start(res *http.Response, ttl time.Duration, shared bool) error {
	now := f.c.now()
	h := res.Header.Clone()
	for _, k := range []string{"Age", "Content-Length", "X-Cache"} {
		h.Del(k)
	}
	js, err := json.Marshal(meta{Status: res.StatusCode, Header: h, Born: now.Unix() - age(res.Header)})
	if err != nil {
		return err
	}
	if len(js) > maxMeta {
		return errors.New("response header too large")
	}
	f.c.mu.Lock()
	f.c.seq++
	name := filepath.Join(f.c.dir, strconv.FormatUint(f.c.seq, 36))
	f.c.mu.Unlock()
	f.e = &entry{key: f.key, domain: f.site.Domain, path: f.path, file: name, expires: now.Add(ttl), shared: shared}
	f.want = res.ContentLength
	if f.file, err = os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
		return err
	}
	f.write(append(binary.BigEndian.AppendUint32(nil, uint32(len(js))), js...))
	if f.want > 0 {
		f.want += f.size
	} else if f.want == 0 {
		f.want = f.size
	}
	return nil
}

// write appends p, or gives up when the object may no longer be stored.
func (f *Fill) write(p []byte) {
	if f.file == nil || len(p) == 0 {
		return
	}
	n := int64(len(p))
	f.c.mu.Lock()
	ok := !f.dead && f.size+n <= min(maxObject, f.c.max/8) && f.c.makeRoom(n)
	if ok {
		f.c.bytes += n
		f.size += n
	}
	f.c.unlock()
	if ok {
		_, err := f.file.Write(p)
		if err == nil {
			return
		}
		f.c.warn("writing to the cache failed", err)
	}
	f.Close()
}

// commit makes the object available.
func (f *Fill) commit() {
	if f.file == nil {
		return
	}
	if f.want >= 0 && f.size != f.want {
		f.Close()
		return
	}
	if err := f.file.Close(); err != nil {
		f.c.warn("writing to the cache failed", err)
		f.Close()
		return
	}
	c := f.c
	c.mu.Lock()
	defer c.unlock()
	f.file = nil
	f.forget()
	if f.dead {
		c.drop(f.e.file, f.size)
		return
	}
	f.dead = true
	if old := c.domains[f.site.Domain][f.key]; old != nil {
		c.remove(old)
	}
	if c.domains[f.site.Domain] == nil {
		c.domains[f.site.Domain] = map[key]*entry{}
	}
	f.e.size = f.size
	f.e.el = c.lru.PushFront(f.e)
	c.domains[f.site.Domain][f.key] = f.e
	c.makeRoom(0)
}

// forget lets the next miss store the object. c.mu is held.
func (f *Fill) forget() {
	if f.c.fills[f.key] == f {
		delete(f.c.fills, f.key)
	}
}

// Close gives up unless the object has been stored completely. It may be
// called more than once.
func (f *Fill) Close() {
	if f.file != nil {
		f.file.Close()
	}
	c := f.c
	c.mu.Lock()
	defer c.unlock()
	f.forget()
	f.dead = true
	if f.file != nil {
		c.drop(f.e.file, f.size)
		f.file = nil
	}
}

type tee struct {
	src io.ReadCloser
	f   *Fill
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	t.f.write(p[:n])
	switch {
	case err == io.EOF:
		t.f.commit()
	case err != nil:
		t.f.Close()
	}
	return n, err
}

func (t *tee) Close() error {
	t.f.Close()
	return t.src.Close()
}

// ---- serving

// Object is a stored response ready to be served.
type Object struct {
	c    *Cache
	e    *entry
	file *os.File
	meta meta
	body *bodyReader
}

func (c *Cache) open(e *entry) (*Object, error) {
	f, err := os.Open(e.file)
	if err != nil {
		return nil, err
	}
	o := &Object{c: c, e: e, file: f}
	var n [4]byte
	if _, err = io.ReadFull(f, n[:]); err == nil {
		js := make([]byte, min(binary.BigEndian.Uint32(n[:]), maxMeta))
		if _, err = io.ReadFull(f, js); err == nil {
			err = json.Unmarshal(js, &o.meta)
		}
		off := int64(len(n) + len(js))
		o.body = &bodyReader{SectionReader: io.NewSectionReader(f, off, e.size-off)}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return o, nil
}

// bodyReader remembers a disk error, which http.ServeContent swallows.
type bodyReader struct {
	*io.SectionReader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.SectionReader.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// Serve answers r, including conditional and range requests, and closes o. On
// an error the response is incomplete and the connection must be aborted.
func (o *Object) Serve(w http.ResponseWriter, r *http.Request) error {
	defer o.c.release(o.e)
	defer o.file.Close()
	h := w.Header()
	for k, v := range o.meta.Header {
		h[k] = v
	}
	if _, ok := h["Content-Type"]; !ok {
		h["Content-Type"] = nil // or net/http would guess one the origin did not send
	}
	h.Set("Age", strconv.FormatInt(max(o.c.now().Unix()-o.meta.Born, 0), 10))
	h.Set("Content-Length", strconv.FormatInt(o.body.Size(), 10))
	if o.meta.Status == http.StatusOK {
		modified, _ := http.ParseTime(h.Get("Last-Modified"))
		http.ServeContent(w, r, "", modified, o.body)
		return o.body.err
	}
	w.WriteHeader(o.meta.Status)
	if r.Method == http.MethodHead {
		return nil
	}
	_, err := io.Copy(w, o.body)
	return err
}
