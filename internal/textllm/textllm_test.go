// SPDX-License-Identifier: Apache-2.0

package textllm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompleteSendsAChatRequestAndReturnsTheText(t *testing.T) {
	var got chatRequest
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"note\":\"hi\"}"}}]}`))
	}))
	defer srv.Close()

	c, err := New(Config{Endpoint: srv.URL + "/v1/", Model: "m", APIKey: "k"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, err := c.Complete(context.Background(), Request{System: "sys", User: "usr", JSON: true})
	if err != nil {
		t.Fatal(err)
	}
	if text != `{"note":"hi"}` {
		t.Errorf("text = %q", text)
	}
	if path != "/v1/chat/completions" || auth != "Bearer k" {
		t.Errorf("path %q auth %q", path, auth)
	}
	if got.Model != "m" || len(got.Messages) != 2 || got.Messages[0].Role != "system" ||
		got.ResponseFormat["type"] != "json_object" {
		t.Errorf("request = %+v", got)
	}
}

func TestCompleteReportsAnErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	defer srv.Close()
	c, _ := New(Config{Endpoint: srv.URL, Model: "m", APIKey: "k"}, nil)
	_, err := c.Complete(context.Background(), Request{User: "u"})
	if err == nil || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "slow down") {
		t.Errorf("err = %v", err)
	}
}

func TestARateLimitAnswerIsATypedErrorCarryingRetryAfter(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		header string
		want   time.Duration
	}{
		"seconds":   {"3", 3 * time.Second},
		"none":      {"", 0},
		"malformed": {"soon", 0},
		"negative":  {"-5", 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.header != "" {
				w.Header().Set("Retry-After", c.header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
		}))
		cl, _ := New(Config{Endpoint: srv.URL, Model: "m", APIKey: "k"}, nil)
		_, err := cl.Complete(context.Background(), Request{User: "u"})
		srv.Close()
		var rl *RateLimitedError
		if !errors.Is(err, ErrRateLimited) || !errors.As(err, &rl) || rl.RetryAfter != c.want {
			t.Errorf("%s: err = %v, want a rate limit with RetryAfter %s", name, err, c.want)
		}
	}
	// Other failures are not rate limits.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	cl, _ := New(Config{Endpoint: srv.URL, Model: "m", APIKey: "k"}, nil)
	if _, err := cl.Complete(context.Background(), Request{User: "u"}); err == nil || errors.Is(err, ErrRateLimited) {
		t.Errorf("a 502 is %v, want a plain error", err)
	}
}

func TestRetryAfterReadsAnHTTPDate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if got := retryAfter(now.Add(7*time.Second).Format(http.TimeFormat), now); got != 7*time.Second {
		t.Errorf("date = %s, want 7s", got)
	}
	if got := retryAfter(now.Add(-time.Minute).Format(http.TimeFormat), now); got != 0 {
		t.Errorf("past date = %s, want 0", got)
	}
}

func TestNewRefusesAnIncompleteConfiguration(t *testing.T) {
	for _, cfg := range []Config{{}, {Endpoint: "http://x", Model: "m"}, {Endpoint: "ftp://x", Model: "m", APIKey: "k"}} {
		if _, err := New(cfg, nil); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
}
