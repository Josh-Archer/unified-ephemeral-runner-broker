package capacity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/capacity"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/capacity/fakecapacity"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestRepeatedRefreshErrorsPreserveUnavailableNode(t *testing.T) {
	cfg := model.BrokerConfig{Pools: []model.PoolConfig{{
		Name: model.PoolLite,
		Backends: map[model.BackendName]model.BackendConfig{
			model.BackendKubernetes: {Enabled: true},
		},
	}}}
	down := backend.CapacityStatus{MaxRunners: 4, NodeUnavailable: "node NotReady"}
	probe := fakecapacity.NewBackend(model.BackendKubernetes, down)
	reporter := fakecapacity.MapReporter{model.BackendKubernetes: probe}
	manager := capacity.NewManager()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	refresh := func() capacity.Snapshot {
		now = now.Add(30 * time.Second)
		capacity.Refresh(context.Background(), manager, reporter, cfg, now)
		snap, ok := manager.Get(model.BackendKubernetes)
		if !ok {
			t.Fatal("missing capacity snapshot")
		}
		return snap
	}

	refresh()
	for i := 1; i <= 3; i++ {
		failure := errors.New("probe failure " + string(rune('0'+i)))
		probe.SetError(failure)
		snap := refresh()
		if snap.Source != "error" || snap.Err != failure.Error() {
			t.Fatalf("failure %d: unexpected snapshot %+v", i, snap)
		}
		if snap.Status != down {
			t.Fatalf("failure %d: status %+v, want last good %+v", i, snap.Status, down)
		}
		for _, mode := range []string{capacity.FailureModePassThrough, capacity.FailureModeBlock} {
			_, available, reason := capacity.EffectiveMaxRunners(4, 0, snap, true, mode)
			if available || reason != "node-unavailable" {
				t.Fatalf("failure %d mode %s: available=%v reason=%q, want unavailable node", i, mode, available, reason)
			}
		}
	}

	probe.SetStatus(backend.CapacityStatus{MaxRunners: 4})
	snap := refresh()
	_, available, reason := capacity.EffectiveMaxRunners(4, 0, snap, true, capacity.FailureModePassThrough)
	if !available || reason != "live" || snap.Status.NodeUnavailable != "" {
		t.Fatalf("recovery: snapshot %+v available=%v reason=%q", snap, available, reason)
	}
}

func TestRefreshErrorsWithoutGoodSnapshotKeepPassThrough(t *testing.T) {
	cfg := model.BrokerConfig{Pools: []model.PoolConfig{{
		Name: model.PoolLite,
		Backends: map[model.BackendName]model.BackendConfig{
			model.BackendKubernetes: {Enabled: true},
		},
	}}}
	probe := fakecapacity.NewBackend(model.BackendKubernetes, backend.CapacityStatus{})
	probe.SetError(errors.New("probe failure"))
	reporter := fakecapacity.MapReporter{model.BackendKubernetes: probe}
	manager := capacity.NewManager()
	for i := 0; i < 2; i++ {
		capacity.Refresh(context.Background(), manager, reporter, cfg, time.Now().UTC())
		snap, ok := manager.Get(model.BackendKubernetes)
		if !ok || snap.Status != (backend.CapacityStatus{}) {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
		max, available, reason := capacity.EffectiveMaxRunners(4, 0, snap, true, capacity.FailureModePassThrough)
		if max != 4 || !available || reason != "stale-pass-through" {
			t.Fatalf("max=%d available=%v reason=%q", max, available, reason)
		}
	}
}
