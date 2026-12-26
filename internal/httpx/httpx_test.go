package httpx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewDefaultsAndTimeout(t *testing.T) {
	c := New(Options{})
	if c.Timeout != DefaultTimeout {
		t.Fatalf("Timeout = %v, want %v", c.Timeout, DefaultTimeout)
	}
	if c.CheckRedirect == nil {
		t.Fatal("expected default CheckRedirect to refuse redirects")
	}

	c = New(Options{Timeout: -5 * time.Second})
	if c.Timeout != DefaultTimeout {
		t.Fatalf("negative Timeout fell back to %v, want %v", c.Timeout, DefaultTimeout)
	}

	c = New(Options{Timeout: 3 * time.Second})
	if c.Timeout != 3*time.Second {
		t.Fatalf("Timeout = %v, want 3s", c.Timeout)
	}
}

func TestRedirectPolicy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var sameHostHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, target.URL, http.StatusFound)
		case "/same":
			http.Redirect(w, r, srv.URL+"/final", http.StatusFound)
		case "/final":
			sameHostHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	cases := []struct {
		name           string
		allowSameHost  bool
		path           string
		wantStatus     int
		wantTargetHits int32
		wantSameHits   int32
	}{
		{"default refuses cross-host", false, "/cross", http.StatusFound, 0, 0},
		{"default refuses same-host", false, "/same", http.StatusFound, 0, 0},
		{"same-host opt-in refuses cross-host", true, "/cross", http.StatusFound, 0, 0},
		{"same-host opt-in follows same-host", true, "/same", http.StatusOK, 0, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetHits.Store(0)
			sameHostHits.Store(0)
			client := New(Options{Timeout: 2 * time.Second, AllowSameHostRedirects: tc.allowSameHost})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if targetHits.Load() != tc.wantTargetHits {
				t.Fatalf("target hits = %d, want %d", targetHits.Load(), tc.wantTargetHits)
			}
			if sameHostHits.Load() != tc.wantSameHits {
				t.Fatalf("same hits = %d, want %d", sameHostHits.Load(), tc.wantSameHits)
			}
		})
	}

	t.Run("same-host opt-in refuses https downgrade", func(t *testing.T) {
		orig, _ := http.NewRequest(http.MethodGet, "https://example.com/a", nil)
		next, _ := http.NewRequest(http.MethodGet, "http://example.com/b", nil)
		if err := sameHostRedirect(next, []*http.Request{orig}); !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatalf("got %v, want ErrUseLastResponse", err)
		}
	})
}

func TestWithoutRedirectsDoesNotMutateCaller(t *testing.T) {
	orig := New(Options{Timeout: 4 * time.Second, AllowSameHostRedirects: true})
	orig.CheckRedirect = nil
	copied := WithoutRedirects(orig)
	if orig.CheckRedirect != nil {
		t.Fatal("caller client was mutated")
	}
	if copied == orig || copied.CheckRedirect == nil || copied.Timeout != 4*time.Second {
		t.Fatalf("unexpected copied client: %#v", copied)
	}
	if got := WithoutRedirects(nil); got == nil || got.CheckRedirect == nil || got.Timeout != DefaultTimeout {
		t.Fatalf("WithoutRedirects(nil) = %#v", got)
	}
}

func TestReadBodyAndDecodeJSON(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		code    int
		body    string
		max     int64
		wantErr error
		wantSub string
	}{
		{
			name:   "valid json",
			status: "200 OK",
			code:   http.StatusOK,
			body:   `{"ok":true}`,
			max:    64,
		},
		{
			name:    "oversize body",
			status:  "200 OK",
			code:    http.StatusOK,
			body:    `{"data":"` + strings.Repeat("x", 100) + `"}`,
			max:     32,
			wantErr: ErrBodyTooLarge,
		},
		{
			name:    "html 502 error body",
			status:  "502 Bad Gateway",
			code:    http.StatusBadGateway,
			body:    "<html>\n<body>  502 Bad\tGateway  " + strings.Repeat("a", 400) + "</body></html>",
			max:     1024,
			wantSub: "HTTP 502 Bad Gateway: <html> <body> 502 Bad Gateway",
		},
		{
			name:    "empty 500 error body",
			status:  "500 Internal Server Error",
			code:    http.StatusInternalServerError,
			body:    "   \n\t ",
			max:     64,
			wantSub: "HTTP 500 Internal Server Error: empty response body",
		},
		{
			name:    "invalid json on 200",
			status:  "200 OK",
			code:    http.StatusOK,
			body:    "not json",
			max:     64,
			wantSub: "HTTP 200 OK: invalid JSON response",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				Status:     tc.status,
				StatusCode: tc.code,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			var out map[string]any
			err := DecodeJSON(resp, tc.max, &out)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.wantSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty", "", 0},
		{"garbage", "abc", 0},
		{"negative", "-5", 0},
		{"zero", "0", 0},
		{"seconds", "7", 7 * time.Second},
		{"one hour", "3600", time.Hour},
		{"huge seconds capped", "9999999999999", MaxRetryAfter},
		{"int64 overflow capped", "99999999999999999999999999999", MaxRetryAfter},
		{"negative int64 overflow zero", "-99999999999999999999999999999", 0},
		{"http date future", now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
		{"http date far future capped", now.Add(24 * time.Hour).Format(http.TimeFormat), MaxRetryAfter},
		{"http date past", now.Add(-time.Hour).Format(http.TimeFormat), 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseRetryAfter(tc.in, now); got != tc.want {
				t.Fatalf("ParseRetryAfter(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestDoHonorsRetryAfterCapAndJitter(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"hi":1}` {
			t.Errorf("unexpected body on attempt: %q", string(body))
		}
		switch hits.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.Header().Set("Retry-After", "9999999999999")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	var sleeps []time.Duration
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, bytes.NewReader([]byte(`{"hi":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	client := New(Options{Timeout: 5 * time.Second})
	resp, err := Do(context.Background(), client, req, RetryOptions{
		MaxAttempts:    3,
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     5 * time.Second,
		Jitter:         0.2,
		Rand:           func() float64 { return 0.5 }, // factor = 0.9
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(sleeps) != 2 {
		t.Fatalf("sleeps = %v, want 2 entries", sleeps)
	}
	// Attempt 1: Retry-After 2s * 0.9 = 1.8s
	// Attempt 2: huge Retry-After capped at 5s * 0.9 = 4.5s
	if sleeps[0] != 1800*time.Millisecond || sleeps[1] != 4500*time.Millisecond {
		t.Fatalf("sleeps = %v, want [1.8s 4.5s]", sleeps)
	}
}
