package tier

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func providerOnlyRefresher(t *testing.T, providerBody string, now time.Time, rule model.TierRuleConfig) *ConfigRefresher {
	t.Helper()
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(providerBody))
	}))
	t.Cleanup(providerServer.Close)
	rule.ProviderRef = "aws-main"
	refresher := NewConfigRefresher(model.BrokerConfig{
		Broker: model.BrokerRuntimeConfig{
			TierRouting: model.TierRoutingConfig{
				Enabled: true,
				Providers: map[string]model.TierProviderConfig{
					"aws-main": {Provider: "aws", Mode: "free-tier", SecretRef: "aws"},
				},
			},
		},
		Pools: []model.PoolConfig{{
			Name: model.PoolLite,
			Backends: map[model.BackendName]model.BackendConfig{
				model.BackendCodeBuild: {TierRules: []model.TierRuleConfig{rule}},
			},
		}},
	}, staticSecretReader{"aws": {"snapshot_url": providerServer.URL}})
	refresher.now = func() time.Time { return now }
	return refresher
}

// A provider snapshot that reports burn_rate must drive the projection even
// when no burnRateQuery is configured (the provider is the only source).
func TestConfigRefresherProjectsProviderBurnRate(t *testing.T) {
	now := time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC)
	// 50/100 used now; 0.001/s for the remaining 24h window adds 86.4.
	body := `{"limit":100,"used":50,"burn_rate":0.001,"window_end":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `","updated_at":"` + now.Format(time.RFC3339) + `"}`
	refresher := providerOnlyRefresher(t, body, now, model.TierRuleConfig{
		Name: "codebuild-free-tier", HardLimitRatio: 0.95, Action: ActionDisable,
	})
	decisions, err := refresher.Refresh(context.Background())
	if err != nil {
		t.Fatalf("refresh returned error: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("expected one decision, got %d", len(decisions))
	}
	if decisions[0].State != StateApproaching {
		t.Fatalf("expected approaching from provider burn_rate projection, got %+v", decisions[0])
	}
	if !strings.Contains(decisions[0].Reason, "projected usage") {
		t.Fatalf("expected projected usage in reason, got %q", decisions[0].Reason)
	}
}

// Without a burn rate the same usage stays healthy, so the projection above
// really comes from the provider's burn_rate.
func TestConfigRefresherProviderWithoutBurnRateStaysHealthy(t *testing.T) {
	now := time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC)
	body := `{"limit":100,"used":50,"window_end":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `","updated_at":"` + now.Format(time.RFC3339) + `"}`
	refresher := providerOnlyRefresher(t, body, now, model.TierRuleConfig{
		Name: "codebuild-free-tier", HardLimitRatio: 0.95, Action: ActionDisable,
	})
	decisions, err := refresher.Refresh(context.Background())
	if err != nil {
		t.Fatalf("refresh returned error: %v", err)
	}
	if len(decisions) != 1 || decisions[0].State != StateHealthy {
		t.Fatalf("expected one healthy decision, got %+v", decisions)
	}
}

// A configured burnRateQuery still wins over the provider's burn_rate.
func TestConfigRefresherBurnRateQueryOverridesProviderBurnRate(t *testing.T) {
	now := time.Date(2026, 5, 7, 12, 0, 0, 0, time.UTC)
	body := `{"limit":100,"used":50,"burn_rate":0.001,"window_end":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `","updated_at":"` + now.Format(time.RFC3339) + `"}`
	prometheusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1715097600,"0.0000001"]}}`))
	}))
	defer prometheusServer.Close()
	refresher := providerOnlyRefresher(t, body, now, model.TierRuleConfig{
		Name: "codebuild-free-tier", BurnRateQuery: "uecb:burn", HardLimitRatio: 0.95, Action: ActionDisable,
	})
	refresher.cfg.Broker.TierRouting.Prometheus.URL = prometheusServer.URL
	decisions, err := refresher.Refresh(context.Background())
	if err != nil {
		t.Fatalf("refresh returned error: %v", err)
	}
	if len(decisions) != 1 || decisions[0].State != StateHealthy {
		t.Fatalf("expected burnRateQuery to override provider burn_rate and stay healthy, got %+v", decisions)
	}
}
