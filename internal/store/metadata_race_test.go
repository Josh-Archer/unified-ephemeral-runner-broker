package store

import (
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// uecb#293: SweepExpired passes a status returned by List/Get to a backend's
// Cleanup, which reads status.Metadata, while other paths update the same
// allocation. The stores must never hand out (or retain) a map that a caller
// can mutate concurrently with another reader. Run with -race.
func TestStoresIsolateAllocationMetadataFromConcurrentWriters(t *testing.T) {
	fileStore, err := NewFile(filepath.Join(t.TempDir(), "allocations.json"))
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]Store{"memory": NewMemory(), "file": fileStore}
	for name, s := range stores {
		s := s
		t.Run(name, func(t *testing.T) {
			const id = "alloc-1"
			if err := s.Save(model.AllocationStatus{
				ID:       id,
				State:    model.StateReady,
				Metadata: map[string]string{"namespace": "arc-runners"},
			}); err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			start := make(chan struct{})
			run := func(fn func(i int)) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for i := 0; i < 200; i++ {
						fn(i)
					}
				}()
			}
			// Sweeper: list/get then read metadata like Backend.Cleanup does.
			run(func(int) {
				for _, status := range s.List() {
					_ = status.Metadata["namespace"]
				}
			})
			run(func(int) {
				status, _ := s.Get(id)
				_ = status.Metadata["namespace"]
			})
			// Writer mutating the map it was handed inside an update, in place.
			run(func(i int) {
				_, _, _ = s.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
					current.Metadata["writer-update"] = strconv.Itoa(i)
					return true
				})
			})
			// Writer mutating a Get result in place and saving it back.
			run(func(i int) {
				status, _ := s.Get(id)
				status.Metadata["writer-save"] = strconv.Itoa(i)
				_ = s.Save(status)
			})
			close(start)
			wg.Wait()

			final, ok := s.Get(id)
			if !ok || final.Metadata["namespace"] != "arc-runners" {
				t.Fatalf("metadata lost: %+v", final.Metadata)
			}
			// A caller mutating its copy must not change the stored record.
			final.Metadata["namespace"] = "mutated"
			if again, _ := s.Get(id); again.Metadata["namespace"] != "arc-runners" {
				t.Fatalf("stored metadata aliased the returned map: %+v", again.Metadata)
			}
		})
	}
}
