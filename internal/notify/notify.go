// Package notify delivers alerts to a webhook and to Telegram.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"gozar/internal/model"
)

// ErrNotConfigured means that there is nowhere to send alerts to.
var ErrNotConfigured = errors.New("no notification channel is configured")

// Notifier implements ports.Notifier.
type Notifier struct {
	settings func() model.Settings
	log      *slog.Logger
	client   *http.Client

	// Replaced by tests.
	telegram string // base URL of the Bot API
	backoff  []time.Duration
}

// New returns a Notifier that reads the current settings for every alert.
func New(settings func() model.Settings, log *slog.Logger) *Notifier {
	return &Notifier{settings: settings, log: log,
		telegram: "https://api.telegram.org",
		backoff:  []time.Duration{2 * time.Second, 5 * time.Second},
		client: &http.Client{
			Timeout: 10 * time.Second,
			// An alert goes where the admin said and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Send implements ports.Notifier. It returns ErrNotConfigured when there is no
// channel.
func (n *Notifier) Send(ctx context.Context, a model.Alert) error {
	s := n.settings()
	text := message(s.BrandName, a)
	type channel struct {
		name, url string
		body      any
	}
	var channels []channel
	if s.Notify.WebhookURL != "" {
		channels = append(channels, channel{"webhook", s.Notify.WebhookURL, struct {
			model.Alert
			Text string `json:"text"`
		}{a, text}})
	}
	if s.Notify.TelegramToken != "" && s.Notify.TelegramChatID != "" {
		channels = append(channels, channel{"telegram", n.telegram + "/bot" + url.PathEscape(s.Notify.TelegramToken) + "/sendMessage", map[string]any{
			"chat_id": s.Notify.TelegramChatID, "text": text, "link_preview_options": map[string]any{"is_disabled": true}}})
	}
	if len(channels) == 0 {
		return ErrNotConfigured
	}
	errs := make([]error, len(channels))
	var wg sync.WaitGroup
	for i, c := range channels {
		wg.Go(func() {
			if err := n.deliver(ctx, c.name, c.url, c.body); err != nil {
				errs[i] = fmt.Errorf("%s: %w", c.name, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// deliver posts body as JSON, trying again when that could help.
func (n *Notifier) deliver(ctx context.Context, name, to string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		again, err := n.post(ctx, to, data)
		if err == nil || !again || try == len(n.backoff) {
			return err
		}
		n.log.Warn("delivering an alert failed, will retry", "channel", name, "err", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(n.backoff[try]):
		}
	}
}

// post makes one attempt. Its errors never contain the URL, which is a secret
// for Telegram and for many webhooks.
func (n *Notifier) post(ctx context.Context, to string, data []byte) (again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(data))
	if err != nil {
		return false, errors.New("the URL is invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Gozar")
	res, err := n.client.Do(req)
	if err != nil {
		if u := (*url.Error)(nil); errors.As(err, &u) {
			err = u.Err
		}
		return ctx.Err() == nil, err
	}
	defer res.Body.Close()
	// This is how Telegram explains a refusal.
	var reply struct{ Description string }
	_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&reply)
	if res.StatusCode/100 == 2 {
		return false, nil
	}
	err = fmt.Errorf("HTTP status %d", res.StatusCode)
	if reply.Description != "" {
		err = fmt.Errorf("%w: %.200s", err, reply.Description)
	}
	return res.StatusCode/100 == 5 || res.StatusCode == http.StatusTooManyRequests, err
}
