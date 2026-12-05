package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestFileRecordWritesSkipNoOpsAndSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allocations.json")
	legacy := fileSnapshot{Allocations: map[string]model.AllocationStatus{
		"keep-ready": {ID: "keep-ready", State: model.StateReady, Pool: model.PoolFull},
		"keep-pend":  {ID: "keep-pend", State: model.StatePending, Pool: model.PoolFull, Error: "no capacity"},
	}}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.markerPath()); !os.IsNotExist(err) {
		t.Fatalf("legacy snapshot should stay authoritative until a mutation, stat=%v", err)
	}
	ready, ok := s.Get("keep-ready")
	if !ok || ready.State != model.StateReady {
		t.Fatalf("legacy reload ready: ok=%v %+v", ok, ready)
	}

	ready.Error = "still ready"
	if err := s.Save(ready); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("legacy snapshot should be removed after import, stat=%v", err)
	}
	if _, err := os.Stat(s.markerPath()); err != nil {
		t.Fatalf("marker: %v", err)
	}
	pendPath, err := s.allocationRecordPath("keep-pend")
	if err != nil {
		t.Fatal(err)
	}
	pendBefore, err := os.ReadFile(pendPath)
	if err != nil {
		t.Fatal(err)
	}
	writes, nbytes := s.DurabilityStats()
	for i := 0; i < 50; i++ {
		if err := s.Save(ready); err != nil {
			t.Fatal(err)
		}
	}
	if w, b := s.DurabilityStats(); w != writes || b != nbytes {
		t.Fatalf("identical saves wrote payloads %d->%d bytes %d->%d", writes, w, nbytes, b)
	}
	pendAfter, err := os.ReadFile(pendPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(pendBefore) != string(pendAfter) {
		t.Fatal("updating one allocation rewrote another record")
	}

	reloaded, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.Get("keep-ready")
	if !ok || got.Error != "still ready" {
		t.Fatalf("restart lost the update: ok=%v %+v", ok, got)
	}
	if _, ok := reloaded.Get("keep-pend"); !ok {
		t.Fatal("restart lost the untouched allocation")
	}
}

func TestOneAllocationChangeWritesOneBoundedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	s, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("x", 8*1024)
	const records = 32
	for i := 0; i < records; i++ {
		id := "hist-" + itoa(i)
		if err := s.Save(model.AllocationStatus{
			ID: id, State: model.StateCompleted, Error: pad, Pool: model.PoolFull,
		}); err != nil {
			t.Fatal(err)
		}
	}
	untouched, err := os.ReadFile(mustRecordPath(t, s, "hist-0"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := legacySnapshotSize(s)
	if snapshot < records*len(pad) {
		t.Fatalf("snapshot %d is smaller than the records", snapshot)
	}
	writes, nbytes := s.DurabilityStats()
	if err := s.Save(model.AllocationStatus{
		ID: "hist-1", State: model.StateCompleted, Error: pad + "y", Pool: model.PoolFull,
	}); err != nil {
		t.Fatal(err)
	}
	dw, db := s.DurabilityStats()
	dw -= writes
	db -= nbytes
	if dw != 1 {
		t.Fatalf("one allocation change wrote %d payloads, want 1", dw)
	}
	// The payload is the changed record, not the snapshot of every record.
	if db <= 0 || db >= int64(snapshot/2) {
		t.Fatalf("one change wrote %d bytes; snapshot is %d", db, snapshot)
	}
	got, err := os.ReadFile(mustRecordPath(t, s, "hist-0"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(untouched) {
		t.Fatal("unchanged record was rewritten")
	}
}

// TestQueuedCILoopWriteBytes measures a minute of the production queue cadence
// (reconcile every 10s, retryAfter 15s) against a snapshot the size of the
// whole-state rewrite the volume was doing, then scales that minute to an hour
// and a day. The queue claims a retry and then stores the still-pending
// outcome, which is two record writes per due job. Ticks inside the retry
// window write nothing.
func TestQueuedCILoopWriteBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	s, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const (
		historical = 200
		pendingN   = 40
		padBytes   = 3 * 1024
	)
	pad := strings.Repeat("q", padBytes)
	for i := 0; i < historical; i++ {
		id := "done-" + itoa(i)
		if err := s.Save(model.AllocationStatus{
			ID: id, State: model.StateCompleted, Error: pad, Pool: model.PoolFull,
		}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	retryAfter := 15 * time.Second
	pending := make([]model.AllocationStatus, pendingN)
	for i := range pending {
		pending[i] = model.AllocationStatus{
			ID:         "pend-" + itoa(i),
			State:      model.StatePending,
			Error:      "no capacity",
			Pool:       model.PoolFull,
			RetryAfter: start.Add(retryAfter),
			Attempts:   0,
			Request:    &model.AllocationRequest{Pool: model.PoolFull},
		}
		if err := s.Save(pending[i]); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := legacySnapshotSize(s)
	sample, err := os.ReadFile(mustRecordPath(t, s, "done-0"))
	if err != nil {
		t.Fatal(err)
	}

	_, nbytes := s.DurabilityStats()
	saves := 0
	noops := 0
	for step := 1; step <= 6; step++ {
		now := start.Add(time.Duration(step) * 10 * time.Second)
		tickWrites, tickBytes := s.DurabilityStats()
		due := 0
		for i := range pending {
			if pending[i].RetryAfter.After(now) {
				noops++
				continue
			}
			due++
			// Matches reconcileQueuedAllocation: persist the claim, then the
			// still-pending outcome. Both used to rewrite the whole snapshot.
			pending[i].Attempts++
			pending[i].RetryAfter = now.Add(retryAfter)
			if err := s.Save(pending[i]); err != nil {
				t.Fatal(err)
			}
			saves++
			// The outcome save carries the queue reason, as queueAllocation does
			// after the claim save. An unchanged outcome document is not written.
			pending[i].Metadata = map[string]string{"queue_reason": "no-capacity"}
			if err := s.Save(pending[i]); err != nil {
				t.Fatal(err)
			}
			saves++
		}
		if due == 0 {
			if w, b := s.DurabilityStats(); w != tickWrites || b != tickBytes {
				t.Fatalf("no-op tick at %s wrote payloads %d->%d bytes %d->%d", now, tickWrites, w, tickBytes, b)
			}
		}
	}
	_, afterBytes := s.DurabilityStats()
	wrote := afterBytes - nbytes
	before := int64(saves) * int64(snapshot)
	if saves == 0 || wrote <= 0 || wrote*20 >= before {
		t.Fatalf("minute bytes after=%d before=%d saves=%d snapshot=%d", wrote, before, saves, snapshot)
	}
	got, err := os.ReadFile(mustRecordPath(t, s, "done-0"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(sample) {
		t.Fatal("queued retries rewrote a finished allocation")
	}

	const minuteToHour = 60
	beforeHour := before * minuteToHour
	afterHour := wrote * minuteToHour
	t.Logf("queued-ci snapshot_bytes=%d pending=%d historical=%d", snapshot, pendingN, historical)
	t.Logf("simulated_minute saves=%d noop_job_ticks=%d", saves, noops)
	t.Logf("before_bytes minute=%d hour=%d day=%d", before, beforeHour, beforeHour*24)
	t.Logf("after_bytes minute=%d hour=%d day=%d", wrote, afterHour, afterHour*24)
}

func TestFileLeaderLeaseSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	first, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Save(model.AllocationStatus{ID: "live", State: model.StateReady, Pool: model.PoolFull}); err != nil {
		t.Fatal(err)
	}
	ok, err := first.TryAcquireLeadership(context.Background(), LeaderLeaseName, "pod-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	writes, nbytes := first.DurabilityStats()
	ok, err = first.TryAcquireLeadership(context.Background(), LeaderLeaseName, "pod-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("renew: ok=%v err=%v", ok, err)
	}
	// Renewal rewrites the lease file only, not the allocation record.
	dw, db := first.DurabilityStats()
	if dw-writes != 1 || db-nbytes > 4096 {
		t.Fatalf("lease renewal wrote %d payloads / %d bytes", dw-writes, db-nbytes)
	}
	second, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := second.Get("live"); !ok {
		t.Fatal("restart lost the allocation")
	}
	ok, err = second.TryAcquireLeadership(context.Background(), LeaderLeaseName, "pod-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("restart let a second process steal a live lease")
	}
}

func legacySnapshotSize(f *File) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, err := json.MarshalIndent(fileSnapshot{
		Allocations: f.allocations,
		Admission:   f.admission,
		Leader:      f.leader,
	}, "", "  ")
	if err != nil {
		return 0
	}
	return len(data)
}

func mustRecordPath(t *testing.T, f *File, id string) string {
	t.Helper()
	path, err := f.allocationRecordPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
