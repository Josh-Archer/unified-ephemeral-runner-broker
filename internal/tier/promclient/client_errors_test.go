package promclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQueryInstantNonJSONErrorIncludesStatusAndBody(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		body   string
		expect []string
	}{
		{"wrong path", http.StatusNotFound, "404 page not found\n", []string{"HTTP 404 Not Found", "404 page not found"}},
		{"proxy html", http.StatusBadGateway, "<html>\n<body>502 Bad Gateway</body>\n</html>", []string{"HTTP 502 Bad Gateway", "<html> <body>502 Bad Gateway</body> </html>"}},
		{"empty body", http.StatusServiceUnavailable, "", []string{"HTTP 503 Service Unavailable", "empty response body"}},
		{"json non-envelope", http.StatusUnauthorized, `{"message":"unauthorized"}`, []string{"HTTP 401 Unauthorized", `{"message":"unauthorized"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			for _, strict := range []bool{false, true} {
				client := Client{BaseURL: server.URL}
				var err error
				if strict {
					_, err = client.QueryInstantScalar(context.Background(), "up")
				} else {
					_, err = client.QueryInstant(context.Background(), "up")
				}
				if err == nil {
					t.Fatalf("strict=%v: expected error", strict)
				}
				for _, want := range tc.expect {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("strict=%v: error %q does not contain %q", strict, err, want)
					}
				}
				if strings.Contains(err.Error(), "invalid character") {
					t.Fatalf("strict=%v: error leaked raw JSON decode message: %q", strict, err)
				}
			}
		})
	}
}

func TestQueryInstantTruncatesLongErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, strings.Repeat("x", 10_000))
	}))
	defer server.Close()

	_, err := (&Client{BaseURL: server.URL}).QueryInstant(context.Background(), "up")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > 400 || !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated error, got %d bytes", len(err.Error()))
	}
}

func TestQueryInstantPreservesPrometheusErrorOnNon2xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"status":"error","errorType":"bad_data","error":"parse error at char 3"}`)
	}))
	defer server.Close()

	_, err := (&Client{BaseURL: server.URL}).QueryInstant(context.Background(), "up(")
	if err == nil || !strings.Contains(err.Error(), "parse error at char 3 (bad_data)") {
		t.Fatalf("expected prometheus error payload, got %v", err)
	}
}

func TestQueryInstantInvalidJSONOn200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html>login</html>")
	}))
	defer server.Close()

	_, err := (&Client{BaseURL: server.URL}).QueryInstant(context.Background(), "up")
	if err == nil || !strings.Contains(err.Error(), "HTTP 200 OK: invalid JSON response") {
		t.Fatalf("expected invalid JSON error with status, got %v", err)
	}
}

// 8 MiB plus slack: the cap the client must enforce.
const testResponseCap = 8 << 20

func TestQueryInstantRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`)
		chunk := strings.Repeat(`{"metric":{},"value":[1,"1"]},`, 4096)
		for written := 0; written <= testResponseCap; written += len(chunk) {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, `{"metric":{},"value":[1,"1"]}]}}`)
	}))
	defer server.Close()

	_, err := (&Client{BaseURL: server.URL}).QueryInstant(context.Background(), "up")
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}

func TestQueryInstantAcceptsResponseUnderCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`)
		_, _ = io.WriteString(w, strings.Repeat(`{"metric":{},"value":[1,"1"]},`, 10_000))
		_, _ = io.WriteString(w, `{"metric":{},"value":[1,"3"]}]}}`)
	}))
	defer server.Close()

	value, err := (&Client{BaseURL: server.URL}).QueryInstant(context.Background(), "up")
	if err != nil || value != 3 {
		t.Fatalf("expected 3, got %v err=%v", value, err)
	}
}
