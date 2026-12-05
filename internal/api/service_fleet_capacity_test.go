package api

import (
	"context"
	"errors"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/scheduler"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

func TestFleetCapacityAcrossPoolsAndBackends(t *testing.T) {
	s := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.MaxConcurrentRunners = 1
		cfg.Broker.Queue.Enabled = false
		for i := range cfg.Pools {
			if cfg.Pools[i].Name == model.PoolFull {
				arc := cfg.Pools[i].Backends[model.BackendARC]
				arc.MaxRunners = 10
				cfg.Pools[i].Backends[model.BackendARC] = arc
			}
		}
		for i := range cfg.Pools {
			pool := &cfg.Pools[i]
			pool.Backends[model.BackendLambda] = model.BackendConfig{Enabled: true, Healthy: true, MaxRunners: 10}
		}
	})
	ctx := context.Background()
	full, err := s.Allocate(ctx, model.AllocationRequest{
		Pool: model.PoolFull, Backend: backendNamePtr(model.BackendARC), TargetRepository: "owner/first",
	})
	if err != nil {
		t.Fatal(err)
	}
	lite := model.AllocationRequest{
		Pool: model.PoolLite, Backend: backendNamePtr(model.BackendLambda), TargetRepository: "owner/second",
	}
	if _, err := s.Allocate(ctx, lite); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("allocate across pools: got %v, want no capacity", err)
	}
	pool, err := s.resolvePool(model.PoolLite)
	if err != nil {
		t.Fatal(err)
	}
	capacity := s.BuildCapacitySnapshot(pool, lite)[string(model.BackendLambda)]
	if capacity.AvailableSlots != 0 || capacity.Reason != "maxConcurrentRunners(1/1)" {
		t.Fatalf("unexpected capacity snapshot: %+v", capacity)
	}
	fullPool, err := s.resolvePool(model.PoolFull)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.createWarmAllocation(fullPool, model.BackendARC, s.now()); !errors.Is(err, store.ErrNoCapacity) {
		t.Fatalf("prewarm while fleet is full: got %v, want no capacity", err)
	}
	if _, ok := s.Cancel(ctx, full.ID); !ok {
		t.Fatal("failed to release allocation")
	}
	if _, err := s.Allocate(ctx, lite); err != nil {
		t.Fatalf("allocate after release: %v", err)
	}
}
