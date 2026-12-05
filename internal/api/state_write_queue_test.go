package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

// N reconciles inside the retry window must not touch the state files. One
// due retry persists that allocation only, not the rest of the snapshot.
func TestQueueLoopNoOpTicksDoNotWriteState(t *testing.T) {
	cfg := workflowQueueConfig()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: t.TempDir() + "/allocations.json"}
	service := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendKubernetes}), nil)
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }

	ownershipAllocate(t, service, 1001)
	pending := ownershipAllocate(t, service, 1002)
	if pending.State != model.StatePending {
		t.Fatalf("second job should wait for capacity: %+v", pending)
	}
	fs, ok := service.Store().(*store.File)
	if !ok {
		t.Fatalf("store type %T", service.Store())
	}
	if err := fs.Save(model.AllocationStatus{
		ID:        "bulk-history",
		State:     model.StateCompleted,
		Error:     strings.Repeat("y", 256*1024),
		CreatedAt: now.Add(-time.Hour),
		ExpiresAt: now,
		Pool:      model.PoolFull,
	}); err != nil {
		t.Fatal(err)
	}

	writes, nbytes := fs.DurabilityStats()
	for i := 0; i < 8; i++ {
		if n := service.ReconcileQueue(context.Background(), now); n != 0 {
			t.Fatalf("no-op tick %d updated %d allocations", i, n)
		}
	}
	if w, b := fs.DurabilityStats(); w != writes || b != nbytes {
		t.Fatalf("8 no-op ticks wrote payloads %d->%d bytes %d->%d", writes, w, nbytes, b)
	}

	now = now.Add(2 * time.Second)
	if n := service.ReconcileQueue(context.Background(), now); n != 1 {
		t.Fatalf("due tick updated %d allocations, want 1", n)
	}
	w, b := fs.DurabilityStats()
	dWrites, dBytes := w-writes, b-nbytes
	if dWrites < 1 || dWrites > 4 || dBytes <= 0 || dBytes >= 64*1024 {
		t.Fatalf("one due retry wrote %d payloads / %d bytes, want a few bounded record writes", dWrites, dBytes)
	}
	if got, ok := service.Get(pending.ID); !ok || got.State != model.StatePending {
		t.Fatalf("due retry should leave the job pending: ok=%v %+v", ok, got)
	}
}
