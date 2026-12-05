package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// home#4206: a crash mid-write left the state file full of NUL bytes. A failed
// record write must leave the previous record intact, and a successful one
// must leave no temp file behind.
func TestFileStorePersistIsAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allocations.json")
	s, err := NewFile(path)
	if err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	if err := s.Save(model.AllocationStatus{ID: "a1", State: model.StateReady}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	record, err := s.allocationRecordPath("a1")
	if err != nil {
		t.Fatalf("record path: %v", err)
	}
	if _, err := os.Stat(record + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left after successful persist: %v", err)
	}
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	// Block a2's temp file. a1's record must stay byte-for-byte intact.
	blocked, err := s.allocationRecordPath("a2")
	if err != nil {
		t.Fatalf("record path: %v", err)
	}
	if err := os.Mkdir(blocked+".tmp", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := s.Save(model.AllocationStatus{ID: "a2", State: model.StateReady}); err == nil {
		t.Fatal("Save succeeded with an unwritable temp file")
	}
	after, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("failed persist changed the existing record:\nbefore=%s\nafter=%s", before, after)
	}
	reloaded, err := NewFile(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, ok := reloaded.Get("a2"); ok {
		t.Fatal("failed persist published a2")
	}
	if got, ok := reloaded.Get("a1"); !ok || got.State != model.StateReady {
		t.Fatalf("a1 not intact: ok=%v status=%+v", ok, got)
	}
	if err := os.Remove(blocked + ".tmp"); err != nil {
		t.Fatalf("rm: %v", err)
	}

	if err := writeFileAtomic(path, []byte(`{"allocations":{}}`), 0o600); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%v err=%v, want 0600", info.Mode().Perm(), err)
	}
}

// home#4206: NewFromConfig returned NewFile's (*File)(nil) as a non-nil Store
// on error, so callers' nil checks passed and the broker panicked.
func TestNewFromConfigFileErrorReturnsUntypedNil(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	if err := os.WriteFile(path, make([]byte, 64), 0o600); err != nil { // NUL bytes
		t.Fatalf("write: %v", err)
	}
	s, err := NewFromConfig(model.StateStoreConfig{Type: TypeFile, Path: path})
	if err == nil {
		t.Fatal("expected decode error for a NUL-filled state file")
	}
	if s != nil {
		t.Fatalf("store = %#v, want untyped nil", s)
	}
	if !IsNil((*File)(nil)) || !IsNil(nil) || IsNil(NewMemory()) {
		t.Fatal("IsNil misclassifies stores")
	}
}
