package api

import (
	"context"
	"math"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestAllocatePoolRoutingModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode model.RoutingMode
		want []model.BackendName
	}{
		{"omitted", "", []model.BackendName{model.BackendARC, model.BackendARC, model.BackendKubernetes, model.BackendCodeBuild}},
		{"explicit overflow", model.RoutingOverflow, []model.BackendName{model.BackendARC, model.BackendARC, model.BackendKubernetes, model.BackendCodeBuild}},
		{"rotating", model.RoutingRoundRobin, []model.BackendName{model.BackendARC, model.BackendKubernetes, model.BackendCodeBuild, model.BackendARC, model.BackendCodeBuild}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Broker.ARCFirst.SaturationWait = 0
			cfg.Broker.QualityAware.Enabled = true
			pool := &cfg.Pools[1]
			pool.RoutingMode = tc.mode
			pool.Scheduler = "weighted-round-robin"
			pool.Backends = map[model.BackendName]model.BackendConfig{
				model.BackendARC:        {Enabled: true, Healthy: true, MaxRunners: 2, Weight: 3},
				model.BackendKubernetes: {Enabled: true, Healthy: true, MaxRunners: 1, Weight: 2, Capabilities: []string{"docker"}},
				model.BackendCodeBuild:  {Enabled: true, Healthy: true, MaxRunners: 3, Weight: 1, CostClass: 1, Capabilities: []string{"docker"}},
				model.BackendLambda:     {Enabled: true, Healthy: false, MaxRunners: 4},
			}
			// Give round-robin the standard initial order. Overflow must prefer
			// both local backends even with a cheaper configured cloud backend.
			if tc.mode == model.RoutingRoundRobin {
				cloud := pool.Backends[model.BackendCodeBuild]
				cloud.CostClass = 0
				pool.Backends[model.BackendCodeBuild] = cloud
			}
			svc := NewService(cfg, backend.NewRegistry(
				testBackend{name: model.BackendARC}, testBackend{name: model.BackendKubernetes},
				testBackend{name: model.BackendCodeBuild}, testBackend{name: model.BackendLambda},
			), nil)
			ctx := context.Background()
			for i, want := range tc.want {
				request := model.AllocationRequest{Pool: pool.Name}
				if tc.mode == model.RoutingRoundRobin && i == 1 {
					// Removing ARC for this request must preserve Kubernetes's turn.
					request.RequiredCapabilities = []string{"docker"}
				}
				got, err := svc.Allocate(ctx, request)
				if err != nil || got.SelectedBackend != want {
					t.Fatalf("allocation %d = %q, %v; want %q", i, got.SelectedBackend, err, want)
				}
			}
		})
	}
}

func TestAllocatePoolPercentage(t *testing.T) {
	svc := newServiceWithConfig(func(pool *model.PoolConfig) {
		pool.RoutingMode = model.RoutingPercentage
		pool.FairShare.Enabled = true
		arcWeight, cloudWeight := 3, 1
		if pool.Name == model.PoolFull {
			arcWeight, cloudWeight = 1, 3
		}
		pool.Backends = map[model.BackendName]model.BackendConfig{
			model.BackendARC:       {Enabled: true, Healthy: true, MaxRunners: 4, Weight: arcWeight},
			model.BackendCodeBuild: {Enabled: true, Healthy: true, MaxRunners: 4, Weight: cloudWeight},
		}
	})

	// Hold one ARC allocation per pool to give fair-share unequal load scores,
	// while both backends still have capacity for every unpinned request.
	ctx := context.Background()
	arc := model.BackendARC
	pools := []model.PoolName{model.PoolLite, model.PoolFull}
	for _, pool := range pools {
		if _, err := svc.Allocate(ctx, model.AllocationRequest{Pool: pool, Backend: &arc}); err != nil {
			t.Fatalf("pin ARC in %s: %v", pool, err)
		}
	}

	const allocations = 403
	counts := map[model.PoolName]int{}
	for range allocations {
		for _, pool := range pools {
			got, err := svc.Allocate(ctx, model.AllocationRequest{Pool: pool})
			if err != nil {
				t.Fatal(err)
			}
			if got.SelectedBackend == arc {
				counts[pool]++
			}
			if _, ok := svc.Cancel(ctx, got.ID); !ok {
				t.Fatalf("cancel %s failed", got.ID)
			}
		}
	}
	for pool, want := range map[model.PoolName]float64{model.PoolLite: 0.75, model.PoolFull: 0.25} {
		if got := float64(counts[pool]) / allocations; math.Abs(got-want) > 0.01 {
			t.Errorf("%s ARC allocation share = %.3f; want %.2f within 1 percentage point", pool, got, want)
		}
	}
}
