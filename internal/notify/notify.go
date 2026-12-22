// Package notify tells people about problems.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ankasoft/pgstash/internal/store"
)

// Message is one notification.
type Message struct {
	Server string    `json:"server"`
	Host   string    `json:"host"`
	Status string    `json:"status"` // problem, solved or test
	Text   string    `json:"text"`
	Time   time.Time `json:"time"`
}

// Notifier sends messages to every configured channel.
type Notifier struct {
	TelegramToken, TelegramChat string
	Webhook                     string

	telegramAPI string // for tests
}

// Channels names what is configured.
func (n *Notifier) Channels() []string {
	var out []string
	if n.TelegramToken != "" {
		out = append(out, "Telegram")
	}
	if n.Webhook != "" {
		out = append(out, "webhook")
	}
	return out
}

var client = &http.Client{Timeout: 20 * time.Second, Transport: store.Transport()}

// Send tries every channel, and each one up to three times.
func (n *Notifier) Send(ctx context.Context, m Message) error {
	var errs []error
	if n.TelegramToken != "" {
		api := n.telegramAPI
		if api == "" {
			api = "https://api.telegram.org"
		}
		text := m.Text
		if r := []rune(text); len(r) > 3500 { // Telegram refuses more than 4096
			text = string(r[:3500]) + "..."
		}
		err := post(ctx, api+"/bot"+n.TelegramToken+"/sendMessage", true, map[string]any{"chat_id": n.TelegramChat, "text": text})
		if err != nil {
			// Telegram's answer helps, for example "chat not found".
			errs = append(errs, errors.New("Telegram: "+strings.ReplaceAll(err.Error(), n.TelegramToken, "...")))
		}
	}
	if n.Webhook != "" {
		if err := post(ctx, n.Webhook, false, m); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		}
	}
	return errors.Join(errs...)
}

func post(ctx context.Context, url string, detail bool, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return retry(ctx, detail, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err == nil {
			r.Header.Set("Content-Type", "application/json")
		}
		return r, err
	})
}

// Ping tells a monitoring service that a backup arrived. The service raises the
// alarm when pings stop, which also works when this machine is down.
func Ping(ctx context.Context, url string) error {
	return retry(ctx, false, func() (*http.Request, error) { return http.NewRequestWithContext(ctx, http.MethodGet, url, nil) })
}

func retry(ctx context.Context, detail bool, request func() (*http.Request, error)) (err error) {
	for i := range 3 {
		if i > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(time.Duration(i) * 2 * time.Second):
			}
		}
		var again bool
		if again, err = do(request, detail); !again {
			return err
		}
	}
	return err
}

// do never returns the address: it contains the secret. The answer may repeat it,
// so it is only included if the caller asks for detail.
func do(request func() (*http.Request, error), detail bool) (again bool, err error) {
	r, err := request()
	if err != nil {
		return false, errors.New("the address is not valid")
	}
	resp, err := client.Do(r)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return true, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	if resp.StatusCode < 300 {
		return false, nil
	}
	err = fmt.Errorf("answered with status %d", resp.StatusCode)
	if detail {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(b)))
	}
	return resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests, err
}
