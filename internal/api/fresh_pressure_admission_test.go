package api

import (
	"context"
	"errors"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"
)

func TestFreshPressureAdmissionRealAllocate(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pin, install, pass bool
		serviceScope       bool
	}{
		{"pinned with no checker", true, false, false, false}, {"pinned fails despite cached healthy", true, true, false, false},
		{"automatic cannot fall back to denied backend", false, true, false, false}, {"fresh safe admits", true, true, true, false},
		{"service check blocks without checker", true, false, false, true}, {"service check blocks before fallback", false, true, false, true},
		{"service check admits with fresh evidence", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
				cfg.Broker.TierRouting.Enabled = true
				cfg.Broker.TierRouting.FailureMode = tier.FailureModePassThrough
				for i := range cfg.Pools {
					if cfg.Pools[i].Name == model.PoolFull {
						b := cfg.Pools[i].Backends[model.BackendARC]
						if tc.serviceScope {
							cfg.Broker.TierRouting.BackendAdmissionChecks = map[model.BackendName][]model.TierAdmissionCheckConfig{
								model.BackendARC: {{Name: "fixture", Query: "pressure-fixture"}},
							}
						} else {
							b.FreshPressureQuery = "pressure-fixture"
						}
						cfg.Pools[i].Backends = map[model.BackendName]model.BackendConfig{model.BackendARC: b}
					}
				}
			})
			s.tierMgr.SetDecision(tier.Decision{Pool: model.PoolFull, Backend: model.BackendARC, State: tier.StateHealthy})
			if tc.install {
				s.SetFreshPressureCheck(func(_ context.Context, q string) bool {
					if q != "pressure-fixture" {
						t.Fatalf("query = %q", q)
					}
					return tc.pass
				})
			}
			req := model.AllocationRequest{Pool: model.PoolFull}
			if tc.pin {
				b := model.BackendARC
				req.Backend = &b
			}
			status, err := s.Allocate(context.Background(), req)
			if tc.pass {
				if err != nil || status.SelectedBackend != model.BackendARC {
					t.Fatalf("allocation = %+v error=%v", status, err)
				}
				return
			}
			if !errors.Is(err, ErrBackendTierBlocked) || len(s.Store().List()) != 0 {
				t.Fatalf("invalid admission %+v, err=%v, store=%v", status, err, s.Store().List())
			}
		})
	}
}

func TestBackendAdmissionChecksAreServiceScopedAcrossPools(t *testing.T) {
	s := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.BackendAdmissionChecks = map[model.BackendName][]model.TierAdmissionCheckConfig{
			model.BackendAzureFunctions: {{Name: "compute", Query: "aca-compute"}, {Name: "storage", Query: "aca-storage"}},
			model.BackendCloudRun:       {{Name: "grant", Query: "run-grant"}},
		}
	})
	var calls []string
	s.SetFreshPressureCheck(func(_ context.Context, query string) bool {
		calls = append(calls, query)
		return query != "aca-storage" && query != "local-hold"
	})
	for _, pool := range []model.PoolName{model.PoolFull, model.PoolLite} {
		cfg := model.PoolConfig{Name: pool, Backends: map[model.BackendName]model.BackendConfig{
			model.BackendAzureFunctions: {Enabled: true},
			model.BackendCloudRun:       {Enabled: true},
			model.BackendARC:            {Enabled: true},
		}}
		got, err := s.filterFreshPressure(context.Background(), cfg, model.AllocationRequest{})
		if err != nil || len(got.Backends) != 2 || !got.Backends[model.BackendCloudRun].Enabled || !got.Backends[model.BackendARC].Enabled {
			t.Fatalf("%s got %#v, %v", pool, got.Backends, err)
		}
		if len(cfg.Backends) != 3 {
			t.Fatal("input pool changed")
		}
		azure := model.BackendAzureFunctions
		if _, err := s.filterFreshPressure(context.Background(), cfg, model.AllocationRequest{Backend: &azure}); !errors.Is(err, ErrBackendTierBlocked) {
			t.Fatalf("pinned Azure: %v", err)
		}
		run := model.BackendCloudRun
		calls = nil
		if _, err := s.filterFreshPressure(context.Background(), cfg, model.AllocationRequest{Backend: &run}); err != nil || len(calls) != 1 || calls[0] != "run-grant" {
			t.Fatalf("Cloud Run pin ran wrong checks: %v, %v", calls, err)
		}
		cfg.Backends[run] = model.BackendConfig{Enabled: true, FreshPressureQuery: "local-hold"}
		if _, err := s.filterFreshPressure(context.Background(), cfg, model.AllocationRequest{Backend: &run}); !errors.Is(err, ErrBackendTierBlocked) {
			t.Fatalf("service check bypassed existing pool check: %v", err)
		}
	}
}
