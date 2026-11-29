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
	}{
		{"pinned with no checker", true, false, false}, {"pinned fails despite cached healthy", true, true, false},
		{"automatic cannot fall back to denied backend", false, true, false}, {"fresh safe admits", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
				cfg.Broker.TierRouting.Enabled = true
				cfg.Broker.TierRouting.FailureMode = tier.FailureModePassThrough
				for i := range cfg.Pools {
					if cfg.Pools[i].Name == model.PoolFull {
						b := cfg.Pools[i].Backends[model.BackendARC]
						b.FreshPressureQuery = "pressure-fixture"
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
