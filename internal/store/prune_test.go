package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestEffectiveRetentionFileDefault(t *testing.T) {
	if got := EffectiveRetention(model.StateStoreConfig{Type: TypeFile}); got != DefaultFileRetention {
		t.Fatalf("file default = %s, want %s", got, DefaultFileRetention)
	}
	if got := EffectiveRetention(model.StateStoreConfig{Type: TypeFile, Retention: -time.Second}); got != 0 {
		t.Fatalf("negative should disable, got %s", got)
	}
	if got := EffectiveRetention(model.StateStoreConfig{Type: TypeFile, Retention: time.Hour}); got != time.Hour {
		t.Fatalf("explicit = %s", got)
	}
	if got := EffectiveRetention(model.StateStoreConfig{Type: TypeMemory}); got != 0 {
		t.Fatalf("memory default should be off, got %s", got)
	}
}

func TestFilePruneTerminalRemovesOldFinished(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allocations.json")
	s, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	old := model.AllocationStatus{
		ID:        "old-done",
		State:     model.StateCompleted,
		CreatedAt: now.Add(-48 * time.Hour),
		ExpiresAt: now.Add(-24 * time.Hour),
	}
	oldFinished := now.Add(-30 * time.Hour)
	old.FinishedAt = &oldFinished
	fresh := model.AllocationStatus{
		ID:        "fresh-done",
		State:     model.StateFailed,
		CreatedAt: now.Add(-time.Hour),
		ExpiresAt: now,
	}
	live := model.AllocationStatus{
		ID:        "live",
		State:     model.StateReady,
		CreatedAt: now.Add(-72 * time.Hour),
		ExpiresAt: now.Add(time.Hour),
	}
	for _, st := range []model.AllocationStatus{old, fresh, live} {
		if err := s.Save(st); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.PruneTerminal(now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	if _, ok := s.Get("old-done"); ok {
		t.Fatal("old terminal should be gone")
	}
	if _, ok := s.Get("fresh-done"); !ok {
		t.Fatal("fresh terminal should remain")
	}
	if _, ok := s.Get("live"); !ok {
		t.Fatal("live allocation must never prune")
	}
	// Reload from disk to prove persist.
	reloaded, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Get("old-done"); ok {
		t.Fatal("prune must persist")
	}
	if len(reloaded.List()) != 2 {
		t.Fatalf("reloaded size = %d, want 2", len(reloaded.List()))
	}
}

func TestMemoryPruneTerminalNoopWhenDisabled(t *testing.T) {
	s := NewMemory()
	now := time.Now()
	_ = s.Save(model.AllocationStatus{ID: "x", State: model.StateCompleted, CreatedAt: now.Add(-time.Hour)})
	n, err := s.PruneTerminal(now, 0)
	if err != nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, ok := s.Get("x"); !ok {
		t.Fatal("disabled prune deleted a record")
	}
}

func TestStampFinishedOnlyOnFirstTerminalSave(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	running := stampFinished(model.AllocationStatus{ID: "a", State: model.StateReady}, now)
	if running.FinishedAt != nil {
		t.Fatalf("non-terminal state must not be stamped")
	}
	done := stampFinished(model.AllocationStatus{ID: "a", State: model.StateCompleted}, now)
	if done.FinishedAt == nil || !done.FinishedAt.Equal(now) {
		t.Fatalf("terminal state should be stamped, got %v", done.FinishedAt)
	}
	again := stampFinished(done, now.Add(time.Hour))
	if !again.FinishedAt.Equal(now) {
		t.Fatalf("existing FinishedAt must be kept, got %v", again.FinishedAt)
	}
}

func TestAllocationAgeAnchorPrefersFinishedAt(t *testing.T) {
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	finished := created.Add(72 * time.Hour)
	st := model.AllocationStatus{CreatedAt: created, ExpiresAt: created.Add(time.Hour), FinishedAt: &finished}
	if got := allocationAgeAnchor(st); !got.Equal(finished) {
		t.Fatalf("anchor = %v, want FinishedAt %v", got, finished)
	}
	st.FinishedAt = nil
	if got := allocationAgeAnchor(st); !got.Equal(created) {
		t.Fatalf("legacy anchor = %v, want CreatedAt", got)
	}
}

// A job that ran longer than the retention window must keep its terminal
// record for a full retention period after it finishes (uecb#309).
func TestPruneTerminalCountsRetentionFromFinish(t *testing.T) {
	stores := map[string]func(t *testing.T) Store{
		"memory": func(t *testing.T) Store { return NewMemory() },
		"file": func(t *testing.T) Store {
			s, err := NewFile(filepath.Join(t.TempDir(), "allocations.json"))
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			s := mk(t)
			created := time.Now().Add(-72 * time.Hour)
			if err := s.Save(model.AllocationStatus{ID: "long", State: model.StateReady, CreatedAt: created, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if _, ok := s.MarkState("long", model.StateCompleted, time.Now(), ""); !ok {
				t.Fatal("mark completed failed")
			}
			got, _ := s.Get("long")
			if got.FinishedAt == nil {
				t.Fatal("FinishedAt not stamped on completion")
			}
			n, err := s.PruneTerminal(time.Now(), 24*time.Hour)
			if err != nil || n != 0 {
				t.Fatalf("just-finished long job pruned: n=%d err=%v", n, err)
			}
			n, err = s.PruneTerminal(time.Now().Add(25*time.Hour), 24*time.Hour)
			if err != nil || n != 1 {
				t.Fatalf("expected prune after retention, n=%d err=%v", n, err)
			}
			if _, ok := s.Get("long"); ok {
				t.Fatal("record should be gone")
			}
		})
	}
}

func TestFileFinishedAtSurvivesReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	s, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(model.AllocationStatus{ID: "x", State: model.StateFailed, CreatedAt: time.Now().Add(-96 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get("x")
	if !ok || got.FinishedAt == nil {
		t.Fatalf("FinishedAt lost across reload: ok=%v %+v", ok, got.FinishedAt)
	}
	if n, _ := reopened.PruneTerminal(time.Now(), 24*time.Hour); n != 0 {
		t.Fatalf("reloaded just-finished record pruned, n=%d", n)
	}
}
