package cache

import (
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTTL = 4 * time.Hour
	maxTTL     = 365 * 24 * time.Hour
)

// static maps the extensions that are stored without the origin asking for it
// to the content types they must come with. The check defeats cache deception:
// a link to /account/x.css makes many applications answer with the victim's
// account page.
var static = func() map[string][]string {
	m := map[string][]string{}
	for exts, types := range map[string]string{
		"css":    "text/css",
		"js mjs": "text/javascript application/javascript application/x-javascript",
		"png jpg jpeg gif webp avif svg ico bmp tif tiff":                       "image/",
		"woff woff2 ttf otf eot":                                                "font/ application/font application/x-font application/vnd.ms-fontobject application/octet-stream",
		"mp4 m4v m4s webm mov mkv avi ts mp3 m4a aac ogg oga ogv opus wav flac": "video/ audio/ application/ogg application/octet-stream",
		"zip gz tgz bz2 xz zst 7z rar tar iso apk exe msi dmg deb rpm jar bin": "application/octet-stream application/zip application/gzip " +
			"application/vnd. application/x-",
		"pdf doc docx xls xlsx ppt pptx epub": "application/pdf application/msword application/vnd. application/epub+zip application/octet-stream",
		"wasm":                                "application/wasm",
	} {
		for _, e := range strings.Fields(exts) {
			m["."+e] = strings.Fields(types)
		}
	}
	return m
}()

// assets are the static files that pages are built from. The others, such as
// documents and archives, are often meant for one logged-in user by
// applications that forget to say so.
var assets = strings.Fields("css js mjs png jpg jpeg gif webp avif svg ico woff woff2 ttf otf eot wasm")

func isAsset(urlPath string) bool {
	return slices.Contains(assets, strings.TrimPrefix(strings.ToLower(path.Ext(urlPath)), "."))
}

func isStatic(urlPath, contentType string) bool {
	ct := strings.ToLower(contentType)
	return slices.ContainsFunc(static[strings.ToLower(path.Ext(urlPath))], func(p string) bool { return strings.HasPrefix(ct, p) })
}

// cacheable reports whether r may be answered from the cache at all.
func cacheable(r *http.Request) bool {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.ContentLength != 0 || len(r.RequestURI) > maxURL {
		return false
	}
	for _, h := range []string{"Authorization", "Upgrade", "If-Match", "If-Unmodified-Since",
		// These make some frameworks answer for another method or URL than
		// the one in the cache key.
		"X-Http-Method-Override", "X-Http-Method", "X-Method-Override", "X-Original-Url", "X-Rewrite-Url"} {
		if len(r.Header[h]) > 0 {
			return false
		}
	}
	_, noStore := directives(r.Header)["no-store"]
	return !noStore
}

// acceptedCodings reduces Accept-Encoding to the codings in common use, in a
// fixed order.
func acceptedCodings(h http.Header) string {
	var ok [3]bool
	names := [3]string{"br", "gzip", "zstd"}
	for _, line := range h["Accept-Encoding"] {
		for part := range strings.SplitSeq(line, ",") {
			name, params, _ := strings.Cut(part, ";")
			q := 1.0
			if v, found := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q="); found {
				q, _ = strconv.ParseFloat(v, 64)
			}
			if i := slices.Index(names[:], strings.ToLower(strings.TrimSpace(name))); i >= 0 {
				ok[i] = q > 0
			}
		}
	}
	var out []string
	for i, n := range names {
		if ok[i] {
			out = append(out, n)
		}
	}
	return strings.Join(out, ",")
}

// directives parses Cache-Control. A directive given twice keeps its first
// value.
func directives(h http.Header) map[string]string {
	m := map[string]string{}
	for _, line := range h["Cache-Control"] {
		for part := range strings.SplitSeq(line, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			if k = strings.ToLower(k); k == "" {
				continue
			}
			if _, dup := m[k]; !dup {
				m[k] = strings.Trim(v, `"`)
			}
		}
	}
	return m
}

func age(h http.Header) int64 {
	n, err := strconv.ParseInt(h.Get("Age"), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// judge decides whether a response may be stored, for how long, and whether it
// may answer requests that carry cookies.
func (f *Fill) judge(res *http.Response) (ttl time.Duration, shared, ok bool) {
	h := res.Header
	switch res.StatusCode {
	case http.StatusOK, http.StatusMovedPermanently, http.StatusNotFound:
	default:
		return 0, false, false
	}
	if len(h["Set-Cookie"]) > 0 || len(h["Content-Range"]) > 0 || len(res.Trailer) > 0 {
		return 0, false, false
	}
	for _, line := range h["Vary"] {
		for name := range strings.SplitSeq(line, ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "Accept-Encoding") {
				return 0, false, false
			}
		}
	}
	// An origin that echoes the Origin header but forgets to say Vary.
	if o := h.Get("Access-Control-Allow-Origin"); o != "" && o != "*" {
		return 0, false, false
	}
	if enc := strings.ToLower(h.Get("Content-Encoding")); enc != "" && enc != "identity" &&
		!slices.Contains(strings.Split(f.codings, ","), enc) {
		return 0, false, false
	}
	// Without a length or chunks, a broken connection looks like the end.
	if res.ContentLength < 0 && res.ProtoMajor == 1 && !slices.Contains(res.TransferEncoding, "chunked") {
		return 0, false, false
	}

	cc := directives(h)
	for _, no := range []string{"private", "no-store", "no-cache"} {
		if _, found := cc[no]; found {
			return 0, false, false
		}
	}
	if len(cc) == 0 && strings.Contains(strings.ToLower(h.Get("Pragma")), "no-cache") {
		return 0, false, false
	}

	isStatic := res.StatusCode == http.StatusOK && isStatic(f.path, h.Get("Content-Type"))
	_, public := cc["public"]
	shared = isStatic || public
	if f.cookies && !public && !(isStatic && isAsset(f.path)) {
		return 0, false, false
	}
	ttl, explicit := lifetime(h, cc, f.c.now())
	switch {
	case explicit:
		ttl -= time.Duration(min(age(h), int64(maxTTL/time.Second))) * time.Second
	case !isStatic:
		return 0, false, false
	case f.site.TTL > 0:
		ttl = f.site.TTL
	default:
		ttl = defaultTTL
	}
	return min(ttl, maxTTL), shared, ttl > 0
}

// lifetime returns how long the origin says the response stays fresh.
func lifetime(h http.Header, cc map[string]string, now time.Time) (ttl time.Duration, explicit bool) {
	for _, name := range []string{"s-maxage", "max-age"} {
		if v, ok := cc[name]; ok {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return 0, true
			}
			return time.Duration(min(n, int64(maxTTL/time.Second))) * time.Second, true
		}
	}
	if v, ok := h["Expires"]; ok {
		until, err := http.ParseTime(v[0])
		if err != nil {
			return 0, true // "0" and "-1" mean already expired
		}
		if date, err := http.ParseTime(h.Get("Date")); err == nil {
			now = date
		}
		return until.Sub(now), true
	}
	return 0, false
}
