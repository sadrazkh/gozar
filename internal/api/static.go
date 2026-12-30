package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
)

// contentTypes is fixed because the system's own table differs per machine, and
// browsers refuse scripts of the wrong type.
var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".svg":         "image/svg+xml",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".txt":         "text/plain; charset=utf-8",
	".png":         "image/png",
	".ico":         "image/x-icon",
	".woff2":       "font/woff2",
}

// asset is one file of the panel, kept in memory.
type asset struct {
	contentType string
	etag        string // without the quotes
	plain       []byte
	gzipped     []byte // nil when it would not be smaller
}

type static struct{ assets map[string]*asset }

func newStatic(files fs.FS, log *slog.Logger) *static {
	st := &static{assets: map[string]*asset{}}
	err := fs.WalkDir(files, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(files, name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		a := &asset{contentType: contentTypes[path.Ext(name)], etag: hex.EncodeToString(sum[:16]), plain: data}
		if a.contentType == "" {
			a.contentType = "application/octet-stream"
		}
		if ext := path.Ext(name); ext != ".png" && ext != ".woff2" { // already compressed
			if z := compress(data); len(z) < len(data) {
				a.gzipped = z
			}
		}
		st.assets[name] = a
		return nil
	})
	if err != nil {
		log.Error("loading the panel's files failed", "err", err)
	}
	return st
}

func compress(data []byte) []byte {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression) // the level is valid
	zw.Write(data)                                           // a Buffer never fails
	zw.Close()
	return buf.Bytes()
}

func (st *static) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if token, ok := strings.CutPrefix(name, "s/"); ok && token != "" && !strings.Contains(token, "/") {
		name = "share.html"
	}
	if name == "" {
		name = "index.html"
	}
	a := st.assets[name]
	if a == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.contentType)
	h.Set("Cache-Control", "no-cache") // use it, but ask first whether it changed
	body, etag := a.plain, a.etag
	if a.gzipped != nil {
		h.Set("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			h.Set("Content-Encoding", "gzip")
			body, etag = a.gzipped, a.etag+"-gz"
		}
	}
	h.Set("ETag", `"`+etag+`"`)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
}
