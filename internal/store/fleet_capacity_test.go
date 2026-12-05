package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestFleetCapacityMemoryAndFile(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		s := NewMemory()
		testFleetCapacity(t, s, s)
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "allocations.json")
		s, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		testFleetCapacity(t, s, s)
		reopened, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := reopened.SaveWithCapacityLimits(model.AllocationStatus{
			ID: "after-restart", State: model.StateReserved,
		}, CapacityLimits{Fleet: 16}); !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("restarted store admitted a seventeenth reservation: %v", err)
		}
	})
}

func TestPostgresFleetCapacityAcrossConnections(t *testing.T) {
	first, second := postgresTestStores(t)
	testFleetCapacity(t, first, second)
}

func testFleetCapacity(t *testing.T, first, second Store) {
	t.Helper()
	// An allocation from before the fleet limit was enabled must still count.
	legacy := model.AllocationStatus{ID: "legacy", State: model.StateWarm, Pool: "retired"}
	if err := first.Save(legacy); err != nil {
		t.Fatal(err)
	}
	if err := first.Save(model.AllocationStatus{ID: "queued", State: model.StatePending}); err != nil {
		t.Fatal(err)
	}

	const limit = 16
	pools := []model.PoolName{"tiny", "large", "cluster-local"}
	backends := []model.BackendName{"arc-node1", "arc-node2", "arc-desktop", model.BackendLambda, model.BackendCloudRun}
	var workers sync.WaitGroup
	admitted := make(chan model.AllocationStatus, 80)
	for i := 0; i < cap(admitted); i++ {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			s := first
			if i%2 == 0 {
				s = second
			}
			status := model.AllocationStatus{
				ID: fmt.Sprintf("runner-%d", i), State: model.StateReserved,
				Pool: pools[i%len(pools)], SelectedBackend: backends[i%len(backends)],
				Tenant: fmt.Sprintf("tenant-%d", i), Repository: fmt.Sprintf("owner/repo-%d", i),
				RequestedLabels: []string{string(pools[i%len(pools)])},
			}
			// Independent backend groups still share the same fleet ceiling.
			err := s.SaveWithCapacityLimits(status, CapacityLimits{
				Fleet: limit, Group: limit, GroupMembers: []model.BackendName{status.SelectedBackend},
			})
			if err == nil {
				admitted <- status
			} else if !errors.Is(err, ErrNoCapacity) {
				t.Errorf("reserve %s: %v", status.ID, err)
			}
		}(i)
	}
	workers.Wait()
	if got := len(admitted); got != limit-1 {
		t.Fatalf("admitted %d new reservations with one existing, want %d", got, limit-1)
	}
	if got, err := second.CountFleetActive(); err != nil || got != limit {
		t.Fatalf("fleet count = %d, %v; want %d", got, err, limit)
	}

	// Refreshing an existing hold doesn't double count it. Completing that
	// allocation frees exactly one slot, including for a different pool.
	retry := <-admitted
	retry.RequestedLabels = []string{"updated"}
	if err := second.SaveWithCapacityLimits(retry, CapacityLimits{Fleet: limit}); err != nil {
		t.Fatalf("refresh existing reservation: %v", err)
	}
	retry.State = model.StateCompleted
	if err := first.Save(retry); err != nil {
		t.Fatal(err)
	}
	if err := second.SaveWithCapacityLimits(model.AllocationStatus{
		ID: "refill", State: model.StateReserved, Pool: "specialized",
	}, CapacityLimits{Fleet: limit}); err != nil {
		t.Fatalf("replace completed allocation: %v", err)
	}
}
