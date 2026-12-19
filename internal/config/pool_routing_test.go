package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestLoadPoolRoutingMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		field   string
		weight  int
		mode    model.RoutingMode
		wantErr string
	}{
		{name: "omitted", mode: model.RoutingOverflow},
		{name: "overflow", field: "routingMode: overflow", mode: model.RoutingOverflow},
		{name: "round robin", field: "routingMode: round-robin", mode: model.RoutingRoundRobin},
		{name: "percentage", field: "routingMode: percentage", weight: 3, mode: model.RoutingPercentage},
		{name: "unknown", field: "routingMode: random", wantErr: "pools[lite].routingMode"},
		{name: "negative weight", field: "routingMode: percentage", weight: -1, wantErr: "pools[lite].backends[arc].weight"},
		{name: "oversize weight", field: "routingMode: percentage", weight: 101, wantErr: "pools[lite].backends[arc].weight"},
		{name: "weighted round robin", field: "scheduler: weighted-round-robin", weight: 100, mode: model.RoutingOverflow},
		{name: "weighted round robin oversize weight", field: "scheduler: weighted-round-robin", weight: 50000000, wantErr: "pools[lite].backends[arc].weight must be between 0 and 100 with scheduler weighted-round-robin"},
		{name: "weighted round robin mixed case oversize weight", field: "scheduler: Weighted-Round-Robin", weight: 101, wantErr: "pools[lite].backends[arc].weight"},
		{name: "weighted round robin negative weight", field: "scheduler: weighted-round-robin", weight: -1, wantErr: "pools[lite].backends[arc].weight"},
		{name: "round robin scheduler ignores weight", field: "scheduler: round-robin", weight: 500, mode: model.RoutingOverflow},
		{name: "round robin mode ignores weight", field: "routingMode: round-robin", weight: 500, mode: model.RoutingRoundRobin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "broker.yaml")
			if err := os.WriteFile(path, fmt.Appendf(nil, `
pools:
  - name: lite
    %s
    backends:
      arc:
        enabled: true
        healthy: true
        maxRunners: 2
        weight: %d
`, tc.field, tc.weight), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("load error = %v; want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, pool := range cfg.Pools {
				if pool.Name == model.PoolLite {
					if got := pool.EffectiveRoutingMode(); got != tc.mode || pool.Backends[model.BackendARC].Weight != tc.weight {
						t.Fatalf("mode = %q, weight = %d; want %q, %d", got, pool.Backends[model.BackendARC].Weight, tc.mode, tc.weight)
					}
					return
				}
			}
			t.Fatal("missing lite pool")
		})
	}
}
