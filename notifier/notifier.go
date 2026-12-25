// Package notifier posts a deploy result to a chat.
package notifier

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Message is a headline and a few "name: value" lines.
type Message struct {
	Title string
	Lines []string
}

// Notifier sends a message to one chat.
type Notifier interface {
	Notify(ctx context.Context, m Message) error
}

// Slack posts to an incoming webhook.
type Slack struct{ Webhook string }

// Notify implements Notifier.
func (s Slack) Notify(ctx context.Context, m Message) error {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	text := "*" + escape(m.Title) + "*\n" + escape(strings.Join(m.Lines, "\n"))
	if _, err := post(ctx, s.Webhook, map[string]any{"text": text}); err != nil {
		return fmt.Errorf("slack: %w", err)
	}
	return nil
}

// DingTalk posts to a group robot. Secret is needed when the robot uses signed
// requests.
type DingTalk struct{ Webhook, Secret string }

// Notify implements Notifier.
func (d DingTalk) Notify(ctx context.Context, m Message) error {
	address := d.Webhook
	if d.Secret != "" {
		u, err := url.Parse(address)
		if err != nil {
			return errors.New("dingtalk: the webhook is not a valid address")
		}
		q := u.Query()
		stamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
		q.Set("timestamp", stamp)
		q.Set("sign", sign(stamp, d.Secret))
		u.RawQuery = q.Encode()
		address = u.String()
	}
	body, err := post(ctx, address, map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": m.Title,
			"text":  "### " + m.Title + "\n\n" + strings.Join(m.Lines, "\n\n"),
		},
	})
	if err != nil {
		return fmt.Errorf("dingtalk: %w", err)
	}
	// DingTalk answers 200 also when it refuses the message.
	var answer struct {
		Code *int   `json:"errcode"`
		Msg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.Code == nil {
		return errors.New("dingtalk: the answer is not from a DingTalk robot")
	}
	if *answer.Code != 0 {
		return fmt.Errorf("dingtalk: error %d: %s", *answer.Code, answer.Msg)
	}
	return nil
}

func sign(stamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stamp + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// post never puts the address into an error: whoever has it can write to the
// chat.
func post(ctx context.Context, address string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("the webhook is not a valid address")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("status %d: %.200s", res.StatusCode, body)
	}
	return body, nil
}
