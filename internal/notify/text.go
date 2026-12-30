package notify

import (
	"fmt"
	"strconv"
	"strings"

	"gozar/internal/model"
)

// message is the text of an alert: a Persian line, then the same in English.
// The Persian one starts with a Persian word so that it is laid out from right
// to left.
func message(brand string, a model.Alert) string {
	var fa, en string
	switch a.Kind {
	case "quota_warn":
		fa = fmt.Sprintf("دامنه %s: %s از سهمیه مصرف شده است (%s از %s).",
			a.Domain, percentFA(a.Percent), sizeFA(a.Used), sizeFA(a.Limit))
		en = fmt.Sprintf("%s: %d%% of the quota is used (%s of %s).",
			a.Domain, a.Percent, sizeEN(a.Used), sizeEN(a.Limit))
	case "quota_over":
		then := after(a.Action)
		fa = fmt.Sprintf("دامنه %s: سهمیه تمام شد (%s از %s). %s", a.Domain, sizeFA(a.Used), sizeFA(a.Limit), then.fa)
		en = fmt.Sprintf("%s: the quota is used up (%s of %s). %s", a.Domain, sizeEN(a.Used), sizeEN(a.Limit), then.en)
	case "expired":
		then := after(a.Action)
		fa = fmt.Sprintf("دامنه %s: اشتراک به پایان رسید. %s", a.Domain, then.fa)
		en = fmt.Sprintf("%s: the subscription has expired. %s", a.Domain, then.en)
	default:
		fa, en = "این یک پیام آزمایشی است؛ اعلان‌ها درست کار می‌کنند.", "This is a test message; notifications work."
	}
	return "[" + brand + "]\n" + strings.TrimSpace(fa) + "\n" + strings.TrimSpace(en)
}

type sentence struct{ fa, en string }

// after says what happens to visitors now.
func after(action string) sentence {
	switch action {
	case model.OverDirect:
		return sentence{"بازدیدکننده‌ها مستقیم به سرور اصلی فرستاده می‌شوند.", "Visitors are sent directly to the origin."}
	case model.OverBlock:
		return sentence{"سرویس‌دهی متوقف شد.", "It is no longer served."}
	case model.OverThrottle:
		return sentence{"سرعت محدود شد.", "Its speed is limited."}
	}
	return sentence{}
}

var units = []sentence{{"بایت", "B"}, {"کیلوبایت", "KB"}, {"مگابایت", "MB"}, {"گیگابایت", "GB"}, {"ترابایت", "TB"}, {"پتابایت", "PB"}}

// size scales bytes like the panel does, by 1024.
func size(b int64) (number string, unit sentence) {
	v, i := float64(b), 0
	for v >= 1023.95 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0"), units[i]
}

func sizeEN(b int64) string { n, u := size(b); return n + " " + u.en }
func sizeFA(b int64) string { n, u := size(b); return digitsFA(n) + " " + u.fa }

func percentFA(p int) string { return digitsFA(strconv.Itoa(p)) + "٪" }

func digitsFA(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9':
			return '۰' + r - '0'
		case r == '.':
			return '٫'
		}
		return r
	}, s)
}
