package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func postgresTestStores(t *testing.T) (*Postgres, *Postgres) {
	t.Helper()
	dsn := os.Getenv("UECB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("UECB_TEST_POSTGRES_DSN is not set")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("allocation_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})

	cfg.RuntimeParams["search_path"] = schema
	first := &Postgres{db: stdlib.OpenDB(*cfg)}
	t.Cleanup(func() { _ = first.Close() })
	if err := first.migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := &Postgres{db: stdlib.OpenDB(*cfg)}
	t.Cleanup(func() { _ = second.Close() })

	return first, second
}

func TestPostgresAllocationRegistrationPersists(t *testing.T) {
	first, second := postgresTestStores(t)

	readyAt := time.Now().UTC().Truncate(time.Second)
	legacy := model.AllocationStatus{
		ID: "legacy", State: model.StateReady, Pool: model.PoolFull, SelectedBackend: model.BackendARC,
		CreatedAt: readyAt.Add(-35 * time.Minute), ExpiresAt: readyAt.Add(time.Hour),
	}
	if err := first.Save(legacy); err != nil {
		t.Fatal(err)
	}
	if current, ok := second.Get(legacy.ID); !ok || current.ReadyAt != nil || !current.ExpiresAt.Equal(legacy.ExpiresAt) {
		t.Fatalf("legacy allocation did not round-trip: %+v", current)
	}

	launched := legacy
	launched.ID = "launched"
	launched.ReadyAt = &readyAt
	if err := first.Save(launched); err != nil {
		t.Fatal(err)
	}
	observed, ok := second.Get(launched.ID)
	if !ok || observed.ReadyAt == nil || !observed.ReadyAt.Equal(readyAt) || observed.IsRegistered() {
		t.Fatalf("launch did not round-trip: %+v", observed)
	}

	claimAt := readyAt.Add(time.Second)
	if _, saved, err := first.UpdateAllocation(launched.ID, func(current *model.AllocationStatus) bool {
		current.RegisteredAt = &claimAt
		current.ClaimedAt = &claimAt
		return true
	}); err != nil || !saved {
		t.Fatalf("persist runner evidence: saved=%v err=%v", saved, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	current, expired, err := second.UpdateAllocation(observed.ID, func(current *model.AllocationStatus) bool {
		if current.IsRegistered() || current.IsClaimed() {
			return false
		}
		current.State = model.StateExpired
		return true
	})
	if err != nil || expired || current.State != model.StateReady {
		t.Fatalf("an update based on a stale snapshot ignored persisted evidence: current=%+v expired=%v err=%v", current, expired, err)
	}
	if current.ReadyAt == nil || !current.ReadyAt.Equal(readyAt) ||
		!current.IsRegistered() || !current.RegisteredAt.Equal(claimAt) ||
		!current.IsClaimed() || !current.ClaimedAt.Equal(claimAt) {
		t.Fatalf("timestamps did not survive reopening the store: %+v", current)
	}
}
