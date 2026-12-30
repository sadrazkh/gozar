package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gozar/internal/model"
)

const token = "123456:AAsecret-Token_x"

var over = model.Alert{Kind: "quota_over", Domain: "example.com", Used: 11 << 30, Limit: 10 << 30, Percent: 110, Action: model.OverDirect, At: 1}

type received struct {
	path string
	body map[string]any
}

// server answers with the given statuses in turn, repeating the last.
func server(t *testing.T, statuses ...int) (url string, got chan received, count *atomic.Int64) {
	t.Helper()
	got, count = make(chan received, 10), new(atomic.Int64)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(count.Add(1))
		v := received{path: r.URL.Path}
		_ = json.NewDecoder(r.Body).Decode(&v.body)
		got <- v
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(statuses[min(n, len(statuses))-1])
		_, _ = w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	t.Cleanup(s.Close)
	return s.URL, got, count
}

func notifier(log *slog.Logger, telegram string, s model.NotifySettings) *Notifier {
	n := New(func() model.Settings { return model.Settings{BrandName: "Gozar", Notify: s} }, log)
	n.telegram, n.backoff = telegram, []time.Duration{time.Millisecond, time.Millisecond}
	return n
}

var quiet = slog.New(slog.DiscardHandler)

func TestAlertsReachEveryChannel(t *testing.T) {
	t.Parallel()
	hook, hooked, _ := server(t, 204)
	tg, sent, _ := server(t, 200)
	n := notifier(quiet, tg, model.NotifySettings{WebhookURL: hook + "/x", TelegramToken: token, TelegramChatID: "-100"})
	if err := n.Send(context.Background(), over); err != nil {
		t.Fatal(err)
	}
	w := <-hooked
	if w.path != "/x" || w.body["kind"] != "quota_over" || w.body["domain"] != "example.com" || w.body["percent"] != 110.0 || w.body["text"] == "" {
		t.Errorf("webhook got %+v", w)
	}
	m := <-sent
	if m.path != "/bot"+token+"/sendMessage" || m.body["chat_id"] != "-100" || m.body["text"] != w.body["text"] {
		t.Errorf("telegram got %+v", m)
	}
}

func TestNothingConfigured(t *testing.T) {
	t.Parallel()
	for _, s := range []model.NotifySettings{{}, {TelegramToken: token}, {TelegramChatID: "1"}} {
		if err := notifier(quiet, "", s).Send(context.Background(), over); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("err = %v", err)
		}
	}
}

func TestRetriesOnlyWhatMayPass(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		statuses []int
		want     int64
		ok       bool
	}{
		{[]int{500, 429, 200}, 3, true},
		{[]int{503}, 3, false},
		{[]int{400}, 1, false},
		{[]int{302}, 1, false}, // and /elsewhere is not visited
	} {
		url, _, count := server(t, c.statuses...)
		err := notifier(quiet, "", model.NotifySettings{WebhookURL: url}).Send(context.Background(), over)
		if (err == nil) != c.ok || count.Load() != c.want {
			t.Errorf("%v: %d requests, err = %v", c.statuses, count.Load(), err)
		}
	}
}

func TestSecretsStayOutOfErrorsAndLogs(t *testing.T) {
	t.Parallel()
	rejecting, _, _ := server(t, 500, 403)
	for name, base := range map[string]string{"refused": "http://127.0.0.1:1", "rejected": rejecting, "invalid": "http://bad host"} {
		var log bytes.Buffer
		n := notifier(slog.New(slog.NewTextHandler(&log, nil)), base,
			model.NotifySettings{TelegramToken: token, TelegramChatID: "1", WebhookURL: base + "/hook-secret"})
		err := n.Send(context.Background(), over)
		if err == nil {
			t.Fatalf("%s: delivered", name)
		}
		if all := err.Error() + log.String(); strings.Contains(all, "secret") {
			t.Errorf("%s: %s", name, all)
		}
		if name == "rejected" && !strings.Contains(err.Error(), "chat not found") {
			t.Errorf("the reason is missing: %v", err)
		}
	}
}

func TestSendStopsWithItsContext(t *testing.T) {
	t.Parallel()
	url, _, count := server(t, 500)
	n := notifier(quiet, "", model.NotifySettings{WebhookURL: url})
	n.backoff = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := n.Send(ctx, over); err == nil || count.Load() != 1 {
		t.Errorf("err = %v after %d requests", err, count.Load())
	}
}

func TestMessages(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		alert model.Alert
		want  string
	}{
		{model.Alert{Kind: "quota_warn", Domain: "example.com", Used: 1717986918, Limit: 2 << 30, Percent: 80, Action: model.OverBlock},
			"[Gozar]\nدامنه example.com: ۸۰٪ از سهمیه مصرف شده است (۱٫۶ گیگابایت از ۲ گیگابایت).\nexample.com: 80% of the quota is used (1.6 GB of 2 GB)."},
		{over,
			"[Gozar]\nدامنه example.com: سهمیه تمام شد (۱۱ گیگابایت از ۱۰ گیگابایت). بازدیدکننده‌ها مستقیم به سرور اصلی فرستاده می‌شوند.\nexample.com: the quota is used up (11 GB of 10 GB). Visitors are sent directly to the origin."},
		{model.Alert{Kind: "expired", Domain: "example.com", Action: model.OverThrottle},
			"[Gozar]\nدامنه example.com: اشتراک به پایان رسید. سرعت محدود شد.\nexample.com: the subscription has expired. Its speed is limited."},
		{model.Alert{Kind: "test"},
			"[Gozar]\nاین یک پیام آزمایشی است؛ اعلان‌ها درست کار می‌کنند.\nThis is a test message; notifications work."},
	} {
		if got := message("Gozar", c.alert); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.alert.Kind, got, c.want)
		}
	}
	for b, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KB", 1<<20 - 1: "1 MB", 5 << 40: "5 TB"} {
		if got := sizeEN(b); got != want {
			t.Errorf("%d bytes = %s, want %s", b, got, want)
		}
	}
}
