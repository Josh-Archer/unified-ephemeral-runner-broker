package config

import (
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestBackendAdmissionChecksValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.BrokerConfig)
	}{
		{"valid", nil},
		{"unknown backend", func(c *model.BrokerConfig) { delete(c.Pools[0].Backends, model.BackendCloudRun) }},
		{"empty query", func(c *model.BrokerConfig) {
			c.Broker.TierRouting.BackendAdmissionChecks[model.BackendCloudRun][0].Query = " "
		}},
		{"duplicate check name", func(c *model.BrokerConfig) {
			c.Broker.TierRouting.BackendAdmissionChecks[model.BackendCloudRun] = []model.TierAdmissionCheckConfig{{Name: "grant", Query: "a"}, {Name: "grant", Query: "b"}}
		}},
		{"missing Prometheus", func(c *model.BrokerConfig) { c.Broker.TierRouting.Prometheus.URL = "" }},
		{"warm in a second pool", func(c *model.BrokerConfig) {
			c.Pools = append(c.Pools, model.PoolConfig{Name: model.PoolLite, Backends: map[model.BackendName]model.BackendConfig{
				model.BackendCloudRun: {WarmMax: 1},
			}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := model.BrokerConfig{Pools: []model.PoolConfig{{
				Name: model.PoolFull, Backends: map[model.BackendName]model.BackendConfig{model.BackendCloudRun: {Enabled: true}},
			}}}
			cfg.Broker.TierRouting = model.TierRoutingConfig{
				Enabled: true, Prometheus: model.TierPrometheusConfig{URL: "http://prometheus:9090"},
				BackendAdmissionChecks: map[model.BackendName][]model.TierAdmissionCheckConfig{
					model.BackendCloudRun: {{Name: "grant", Query: "run_grant_available"}},
				},
			}
			if tc.change != nil {
				tc.change(&cfg)
			}
			if err := validateTierRouting(cfg); (err != nil) != (tc.change != nil) {
				t.Fatalf("validation = %v", err)
			}
		})
	}
}
