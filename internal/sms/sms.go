// Package sms is the client for an smshub master: it waits for the SMS verification code sent to a number.
package sms

import (
	"context"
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

// ErrNoCode no message with a code reached the number (or mailbox) before the timeout.
var ErrNoCode = errors.New("no verification code received")

// Receiver waits for the verification code sent to a phone number after `since`.
type Receiver interface {
	WaitCode(ctx context.Context, to string, since time.Time) (string, error)
}

// Client talks to smshub's /api/wait. mailhub serves the same /api/wait contract for email codes,
// so the same client waits for those too (set Service for error messages).
type Client struct {
	URL     string
	Token   string
	Timeout time.Duration
	HTTP    *http.Client
	// Service names the hub in error messages; empty means smshub.
	Service string
}

func (c *Client) service() string {
	if c.Service == "" {
		return "smshub"
	}
	return c.Service
}

// WaitCode blocks until smshub reports a message with a code for `to` received after since (minus a
// small clock-skew allowance), or the timeout passes.
func (c *Client) WaitCode(ctx context.Context, to string, since time.Time) (string, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	query := url.Values{
		"to":      {to},
		"since":   {strconv.FormatInt(since.Add(-10*time.Second).UnixMilli(), 10)},
		"timeout": {strconv.Itoa(int(timeout / time.Second))},
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/api/wait?"+query.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	client := c.HTTP
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", c.service(), err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", fmt.Errorf("%w for %s within %s", ErrNoCode, to, timeout)
	default:
		return "", fmt.Errorf("%s: HTTP %d %s", c.service(), resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var message struct {
		Code string `json:"code"`
		From string `json:"from"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return "", fmt.Errorf("%s: %w", c.service(), err)
	}
	if message.Code == "" {
		return "", fmt.Errorf("%w: message from %s has no code", ErrNoCode, message.From)
	}
	return message.Code, nil
}
