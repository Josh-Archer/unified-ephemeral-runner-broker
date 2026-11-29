package tier

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type freshPressureTransport func(*http.Request) (*http.Response, error)

func (f freshPressureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckFreshPressurePrometheusEntryPoint(t *testing.T) {
	prev := http.DefaultTransport
	defer func() { http.DefaultTransport = prev }()
	q := NewConfigRefresher(model.BrokerConfig{Broker: model.BrokerRuntimeConfig{TierRouting: model.TierRoutingConfig{Prometheus: model.TierPrometheusConfig{URL: "http://fake-prometheus.invalid"}}}}, nil)
	for _, tc := range []struct {
		name, resultType, result string
		transportErr, allow      bool
	}{
		{"healthy", "scalar", `[1,"1"]`, false, true},
		{"low pressure reading", "scalar", `[1,"0"]`, false, false},
		{"empty", "vector", `[]`, false, false},
		{"NaN", "scalar", `[1,"NaN"]`, false, false},
		{"multiple data", "vector", `[{"metric":{},"value":[1,"1"]},{"metric":{},"value":[1,"0"]}]`, false, false},
		{"transport", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			http.DefaultTransport = freshPressureTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("query") != "safe-pressure" {
					t.Fatalf("query = %s", r.URL.Query())
				}
				if tc.transportErr {
					return nil, fmt.Errorf("no connection")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"status":"success","data":{"resultType":"%s","result":%s}}`, tc.resultType, tc.result)))}, nil
			})
			if got := q.CheckFreshPressure(context.Background(), "safe-pressure"); got != tc.allow {
				t.Fatalf("allowed %v, want %v", got, tc.allow)
			}
		})
	}
}
