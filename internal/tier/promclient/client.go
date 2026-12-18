package promclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxResponseBytes bounds how much of a Prometheus response is buffered.
// Instant queries used for tier routing are tiny; anything larger is a
// misconfigured URL or a runaway query, not a pressure reading.
const maxResponseBytes = 8 << 20

// maxErrorSnippet bounds the body excerpt included in non-JSON errors.
const maxErrorSnippet = 256

type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

type Client struct {
	BaseURL     string
	BearerToken string
	Timeout     time.Duration
	HTTPDoer    Doer
}

// QueryInstant preserves the historic empty-vector-as-zero routing behavior.
func (c *Client) QueryInstant(ctx context.Context, query string) (float64, error) {
	value, _, err := c.QueryInstantReading(ctx, query)
	return value, err
}

func (c *Client) QueryInstantReading(ctx context.Context, query string) (float64, bool, error) {
	return c.queryInstantReading(ctx, query, false)
}

// QueryInstantScalar rejects vectors and partial/non-successful responses.
func (c *Client) QueryInstantScalar(ctx context.Context, query string) (float64, error) {
	value, _, err := c.queryInstantReading(ctx, query, true)
	return value, err
}

func (c *Client) queryInstantReading(ctx context.Context, query string, strictScalar bool) (float64, bool, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		return 0, false, fmt.Errorf("base url is required")
	}

	reqCtx := ctx
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}

	endpoint, err := url.Parse(strings.TrimRight(c.BaseURL, "/") + "/api/v1/query")
	if err != nil {
		return 0, false, err
	}
	values := endpoint.Query()
	values.Set("query", query)
	endpoint.RawQuery = values.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return 0, false, err
	}
	if token := strings.TrimSpace(c.BearerToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.doer().Do(req)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, false, fmt.Errorf("prometheus query failed: HTTP %s: reading body: %w", resp.Status, err)
	}
	if len(body) > maxResponseBytes {
		return 0, false, fmt.Errorf("prometheus query failed: HTTP %s: response exceeds %d bytes", resp.Status, maxResponseBytes)
	}

	var payload response
	if err := json.Unmarshal(body, &payload); err != nil {
		// Proxies, ingresses and wrong paths answer with HTML or plain text.
		// Report what actually came back instead of a bare decode error.
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return 0, false, fmt.Errorf("prometheus query failed: HTTP %s: %s", resp.Status, bodySnippet(body))
		}
		return 0, false, fmt.Errorf("prometheus query failed: HTTP %s: invalid JSON response: %w", resp.Status, err)
	}
	if payload.Status != "success" {
		if payload.Error != "" {
			return 0, false, fmt.Errorf("prometheus query failed: %s (%s)", payload.Error, payload.ErrorType)
		}
		return 0, false, fmt.Errorf("prometheus query failed: HTTP %s: %s", resp.Status, bodySnippet(body))
	}

	if strictScalar && (resp.StatusCode != http.StatusOK || payload.Data.ResultType != "scalar" || len(payload.Warnings) > 0) {
		return 0, false, fmt.Errorf("pressure query did not produce a complete scalar result")
	}

	value, err := payload.value()
	if err != nil {
		return 0, false, err
	}
	if payload.Data.ResultType == "vector" {
		var result []json.RawMessage
		if err := json.Unmarshal(payload.Data.Result, &result); err != nil {
			return 0, false, err
		}
		if len(result) == 0 {
			return 0, false, nil
		}
	}
	return value, true, nil
}

func bodySnippet(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return "empty response body"
	}
	if len(text) > maxErrorSnippet {
		text = strings.ToValidUTF8(text[:maxErrorSnippet], "") + "..."
	}
	return text
}

func (c *Client) doer() Doer {
	if c.HTTPDoer != nil {
		return c.HTTPDoer
	}
	return &http.Client{Timeout: c.Timeout}
}

type response struct {
	Status    string       `json:"status"`
	ErrorType string       `json:"errorType"`
	Error     string       `json:"error"`
	Warnings  []string     `json:"warnings"`
	Data      responseData `json:"data"`
}

type responseData struct {
	ResultType string          `json:"resultType"`
	Result     json.RawMessage `json:"result"`
}

func (r response) value() (float64, error) {
	switch r.Data.ResultType {
	case "scalar":
		var result []any
		if err := json.Unmarshal(r.Data.Result, &result); err != nil {
			return 0, err
		}
		if len(result) != 2 {
			return 0, fmt.Errorf("unexpected scalar result shape")
		}
		value, ok := result[1].(string)
		if !ok {
			return 0, fmt.Errorf("unexpected scalar value type")
		}
		return strconv.ParseFloat(value, 64)
	case "vector":
		var result []struct {
			Value []json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(r.Data.Result, &result); err != nil {
			return 0, err
		}
		// A query like `a / b or vector(0)` yields two series when a/b has
		// labels (the label-less vector(0) does not match them), and exporter
		// duplicates do the same. Usage is a pressure signal, so take the
		// highest sample rather than failing the whole tier refresh.
		// An empty vector is the same signal as vector(0): the series is
		// absent, so there is no measured pressure. Failing the refresh here
		// logged "tier refresh failed: empty vector result" every minute for
		// a budget query with no samples (home#4633) even though pass-through
		// still allowed the backends.
		if len(result) == 0 {
			return 0, nil
		}
		best := math.Inf(-1)
		for _, sample := range result {
			if len(sample.Value) != 2 {
				return 0, fmt.Errorf("unexpected vector sample shape")
			}
			var raw string
			if err := json.Unmarshal(sample.Value[1], &raw); err != nil {
				return 0, err
			}
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return 0, err
			}
			if math.IsNaN(value) {
				continue
			}
			if value > best {
				best = value
			}
		}
		if math.IsInf(best, -1) {
			return 0, fmt.Errorf("vector result has no numeric samples")
		}
		return best, nil
	default:
		return 0, fmt.Errorf("unsupported result type %q", r.Data.ResultType)
	}
}
