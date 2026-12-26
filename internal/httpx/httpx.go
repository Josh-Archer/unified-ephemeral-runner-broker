package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultTimeout is used when Options.Timeout is zero or negative.
	DefaultTimeout = 15 * time.Second

	// DefaultMaxBodyBytes caps response body reads when maxBytes is zero or negative.
	DefaultMaxBodyBytes int64 = 4 << 20 // 4 MiB

	// DefaultErrorSnippetBytes bounds body excerpts included in non-JSON error messages.
	DefaultErrorSnippetBytes = 256

	// DefaultMaxRedirects bounds same-host redirect chains when opted in.
	DefaultMaxRedirects = 10

	// MaxRetryAfter caps parsed Retry-After durations to prevent overflow and huge waits.
	MaxRetryAfter = time.Hour

	defaultMaxAttempts    = 3
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 10 * time.Second
	defaultJitter         = 0.2
	drainLimitBytes       = 1 << 20
)

// ErrBodyTooLarge is returned by ReadBody and DecodeJSON when a response body
// exceeds the configured byte limit.
var ErrBodyTooLarge = errors.New("http response body too large")

// Options configures an outbound *http.Client constructed by New.
type Options struct {
	// Timeout bounds the full request lifecycle. Non-positive values fall back
	// to DefaultTimeout so outbound clients never run without a deadline.
	Timeout time.Duration

	// Transport overrides the HTTP RoundTripper when non-nil.
	Transport http.RoundTripper

	// AllowSameHostRedirects permits up to DefaultMaxRedirects redirects only
	// when the target URL keeps the same scheme and host (and never downgrades
	// https to http). By default all redirects are refused.
	AllowSameHostRedirects bool
}

// New returns an *http.Client with a mandatory timeout and redirect refusal
// enabled by default.
func New(opts Options) *http.Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: opts.Transport,
	}
	if opts.AllowSameHostRedirects {
		client.CheckRedirect = sameHostRedirect
	} else {
		client.CheckRedirect = refuseRedirect
	}
	return client
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= DefaultMaxRedirects {
		return fmt.Errorf("stopped after %d redirects", DefaultMaxRedirects)
	}
	if len(via) == 0 || via[0] == nil || via[0].URL == nil || req.URL == nil {
		return http.ErrUseLastResponse
	}
	orig := via[0].URL
	if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return http.ErrUseLastResponse
	}
	if !strings.EqualFold(orig.Scheme, req.URL.Scheme) || !strings.EqualFold(orig.Host, req.URL.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

// WithoutRedirects returns a shallow copy of client configured to refuse all
// redirects without mutating the caller's client. A nil client returns a new
// default client with redirects disabled.
func WithoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		return New(Options{})
	}
	copied := *client
	copied.CheckRedirect = refuseRedirect
	return &copied
}

// ReadBody reads up to maxBytes from resp.Body (DefaultMaxBodyBytes when
// maxBytes <= 0). If the body exceeds the limit, ErrBodyTooLarge is returned.
func ReadBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrBodyTooLarge, maxBytes)
	}
	return body, nil
}

// DecodeJSON reads resp.Body with ReadBody and unmarshals it into dst. Non-JSON
// error bodies on non-2xx responses include a short whitespace-collapsed excerpt.
func DecodeJSON(resp *http.Response, maxBytes int64, dst any) error {
	body, err := ReadBody(resp, maxBytes)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, dst); err != nil {
		status := ""
		code := 0
		if resp != nil {
			status = resp.Status
			code = resp.StatusCode
		}
		if code < 200 || code > 299 {
			if status != "" {
				return fmt.Errorf("HTTP %s: %s", status, ErrorSnippet(body, DefaultErrorSnippetBytes))
			}
			return fmt.Errorf("unexpected non-JSON response: %s", ErrorSnippet(body, DefaultErrorSnippetBytes))
		}
		if status != "" {
			return fmt.Errorf("HTTP %s: invalid JSON response: %w", status, err)
		}
		return fmt.Errorf("invalid JSON response: %w", err)
	}
	return nil
}

// ErrorSnippet collapses whitespace and truncates body to maxLen bytes on a
// valid UTF-8 boundary for safe inclusion in error messages.
func ErrorSnippet(body []byte, maxLen int) string {
	if maxLen <= 0 {
		maxLen = DefaultErrorSnippetBytes
	}
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return "empty response body"
	}
	if len(text) > maxLen {
		text = strings.ToValidUTF8(text[:maxLen], "") + "..."
	}
	return text
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date).
// Negative, past, or malformed values return 0. Huge integer values that would
// overflow time.Duration or exceed MaxRetryAfter are capped at MaxRetryAfter.
func ParseRetryAfter(header string, now time.Time) time.Duration {
	v := strings.TrimSpace(header)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		maxSecs := int64(MaxRetryAfter / time.Second)
		if secs >= maxSecs {
			return MaxRetryAfter
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		// Negative out-of-range values should return 0; positive values cap.
		if strings.HasPrefix(v, "-") {
			return 0
		}
		return MaxRetryAfter
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > MaxRetryAfter {
			return MaxRetryAfter
		}
		return d
	}
	return 0
}

// RetryOptions configures Do's retry, backoff, Retry-After, and jitter behavior.
type RetryOptions struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// Jitter is the maximum downward fraction subtracted from each delay (0..1).
	// For example, 0.2 picks a wait in [0.8*delay, delay]. Set DisableJitter to
	// force exact waits.
	Jitter        float64
	DisableJitter bool
	Rand          func() float64
	Now           func() time.Time
	Sleep         func(context.Context, time.Duration) error
}

// Do executes req with retry support for transient transport errors and HTTP
// 408, 429, and 5xx responses. It honors Retry-After capped at MaxBackoff with
// jitter. For requests with a body, req.GetBody must be set for retries to
// resend the body.
func Do(ctx context.Context, client *http.Client, req *http.Request, opts RetryOptions) (*http.Response, error) {
	if client == nil {
		client = New(Options{})
	}
	attempts := opts.MaxAttempts
	if attempts <= 0 {
		attempts = defaultMaxAttempts
	}
	backoff := opts.InitialBackoff
	if backoff <= 0 {
		backoff = defaultInitialBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	jitter := opts.Jitter
	if opts.DisableJitter {
		jitter = 0
	} else if jitter <= 0 {
		jitter = defaultJitter
	} else if jitter > 1 {
		jitter = 1
	}
	randFn := opts.Rand
	if randFn == nil {
		randFn = rand.Float64
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		attemptReq := req.Clone(ctx)
		if attempt > 1 && req.Body != nil {
			if req.GetBody == nil {
				return nil, fmt.Errorf("cannot retry request without GetBody: %w", lastErr)
			}
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attemptReq.Body = body
		}

		resp, err := client.Do(attemptReq)
		if err != nil {
			lastErr = err
			if attempt == attempts || ctx.Err() != nil {
				return nil, err
			}
			if err := sleepFn(ctx, applyJitter(minDuration(backoff, maxBackoff), jitter, randFn)); err != nil {
				return nil, err
			}
			backoff = growBackoff(backoff, maxBackoff)
			continue
		}

		if !isRetryableStatus(resp.StatusCode) || attempt == attempts {
			return resp, nil
		}

		wait := backoff
		if ra := ParseRetryAfter(resp.Header.Get("Retry-After"), nowFn()); ra > wait {
			wait = ra
		}
		wait = minDuration(wait, maxBackoff)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()

		lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		if err := sleepFn(ctx, applyJitter(wait, jitter, randFn)); err != nil {
			return nil, err
		}
		backoff = growBackoff(backoff, maxBackoff)
	}
	return nil, lastErr
}

func isRetryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func growBackoff(current, maxBackoff time.Duration) time.Duration {
	if current > math.MaxInt64/2 {
		return maxBackoff
	}
	next := current * 2
	if next > maxBackoff {
		return maxBackoff
	}
	return next
}

func applyJitter(wait time.Duration, jitter float64, randFn func() float64) time.Duration {
	if jitter <= 0 || wait <= 0 {
		return wait
	}
	r := randFn()
	if r < 0 {
		r = 0
	} else if r > 1 {
		r = 1
	}
	factor := 1 - jitter*r
	return time.Duration(float64(wait) * factor)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
