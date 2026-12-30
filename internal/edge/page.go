package edge

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"gozar/internal/model"
)

//go:embed page.html
var pageHTML string

var pageTemplate = template.Must(template.New("page").Parse(pageHTML))

type pageKind string

// The values are the codes of the JSON form. None of them tells visitors that
// the owner ran out of quota.
const (
	pageUnknownHost pageKind = "unknown_host"
	pageBlocked     pageKind = "blocked"
	pageRegion      pageKind = "region"
	pageRateLimit   pageKind = "rate_limit"
	pageBusy        pageKind = "busy"
	pageUnavailable pageKind = "unavailable"
	pageOrigin      pageKind = "origin"
	pageLoop        pageKind = "loop"
)

type pageText struct{ title, text string }

var pageTexts = map[string]map[pageKind]pageText{
	"en": {
		pageUnknownHost: {"There is no site here", "This address leads to our network, but no site has been set up for it."},
		pageBlocked:     {"Access denied", "This site does not accept visits from your network."},
		pageRegion:      {"Not available in your region", "The owner of this site does not offer it where you are."},
		pageRateLimit:   {"Too many requests", "Please wait a moment and try again."},
		pageBusy:        {"The site is busy", "Many people are visiting right now. Please try again in a moment."},
		pageUnavailable: {"Temporarily unavailable", "This site can't be shown right now. Please try again later."},
		pageOrigin:      {"The site is not responding", "Our network is working, but this site's own server did not answer. Please try again in a few minutes."},
		pageLoop:        {"This site is set up incorrectly", "Its server address leads back to our network."},
	},
	"fa": {
		pageUnknownHost: {"اینجا سایتی نیست", "این نشانی به شبکه‌ی ما می‌رسد، اما سایتی برای آن تنظیم نشده است."},
		pageBlocked:     {"دسترسی مجاز نیست", "این سایت از شبکه‌ی شما بازدید نمی‌پذیرد."},
		pageRegion:      {"در منطقه‌ی شما در دسترس نیست", "صاحب این سایت آن را در محل شما ارائه نمی‌کند."},
		pageRateLimit:   {"درخواست‌ها بیش از حد است", "لطفاً کمی صبر کنید و دوباره تلاش کنید."},
		pageBusy:        {"سایت شلوغ است", "بازدیدکنندگان زیادی در سایت هستند. لطفاً کمی بعد دوباره تلاش کنید."},
		pageUnavailable: {"موقتاً در دسترس نیست", "این سایت اکنون قابل نمایش نیست. لطفاً بعداً دوباره سر بزنید."},
		pageOrigin:      {"سایت پاسخ نمی‌دهد", "شبکه‌ی ما کار می‌کند، اما سرور خود سایت پاسخ نداد. لطفاً چند دقیقه‌ی دیگر دوباره تلاش کنید."},
		pageLoop:        {"تنظیمات این سایت درست نیست", "نشانی سرور این سایت دوباره به شبکه‌ی ما برمی‌گردد."},
	},
}

// writePage sends a self-contained error page, or plain text or JSON to
// clients that are not browsers. host may be empty.
func writePage(w http.ResponseWriter, r *http.Request, set *model.Settings, host string, status int, kind pageKind) {
	lang := language(r.Header.Get("Accept-Language"), set.DefaultLang)
	t := pageTexts[lang][kind]
	accept := strings.ToLower(r.Header.Get("Accept"))
	var out bytes.Buffer
	var contentType string
	switch {
	case strings.Contains(accept, "text/html"):
		contentType = "text/html; charset=utf-8"
		// Writing to a buffer cannot fail, and page_test executes every page.
		_ = pageTemplate.Execute(&out, struct {
			Lang, Title, Text, Support, Brand, Host string
			Status                                  int
		}{lang, t.title, t.text, set.SupportText, set.BrandName, host, status})
	case strings.Contains(accept, "json"):
		contentType = "application/json"
		_ = json.NewEncoder(&out).Encode(map[string]any{
			"error": map[string]any{"code": kind, "status": status, "message": t.title + ". " + t.text}})
	default:
		contentType = "text/plain; charset=utf-8"
		out.WriteString(t.title + "\n" + t.text + "\n")
		if set.SupportText != "" {
			out.WriteString(set.SupportText + "\n")
		}
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Language", lang)
	h.Set("Content-Length", strconv.Itoa(out.Len()))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(out.Bytes())
	}
}

// language picks Persian or English from Accept-Language.
func language(accept, def string) string {
	best, weight := def, 0.0
	for part := range strings.SplitSeq(accept, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		tag, _, _ = strings.Cut(strings.ToLower(tag), "-")
		if tag != "fa" && tag != "en" {
			continue
		}
		q := 1.0
		if v, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			q, _ = strconv.ParseFloat(v, 64)
		}
		if q > weight {
			best, weight = tag, q
		}
	}
	return best
}
