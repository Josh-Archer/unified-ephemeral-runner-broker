package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestHostedHoldsMemoryAndFile(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		s := NewMemory()
		testHostedHolds(t, s, s)
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "allocations.json")
		s, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		testHostedHolds(t, s, s)
		before, _ := s.CountFleetActive()
		if _, err := s.HoldHostedJob(hostedHold("o/r", 900, time.Hour)); err != nil {
			t.Fatal(err)
		}
		reopened, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := reopened.CountFleetActive(); err != nil || got != before+1 {
			t.Fatalf("restarted store counts %d, %v; want %d with the persisted hosted hold", got, err, before+1)
		}
		if released, err := reopened.ReleaseHostedJob("O/R", 900); err != nil || !released {
			t.Fatalf("release after restart = %v, %v", released, err)
		}
		again, err := NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := again.CountFleetActive(); got != before {
			t.Fatalf("released hold survived a restart: %d", got)
		}
	})
}

func TestPostgresHostedHoldsAcrossConnections(t *testing.T) {
	first, second := postgresTestStores(t)
	testHostedHolds(t, first, second)
}

func hostedHold(repo string, id int64, ttl time.Duration) HostedHold {
	now := time.Now()
	return HostedHold{
		Key: HostedHoldKey(repo, id), Repository: repo, JobID: id, Pool: "shared-large",
		CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
}

func testHostedHolds(t *testing.T, first, second Store) {
	t.Helper()
	const limit = 4
	reserve := func(s Store, id string) error {
		return s.SaveWithCapacityLimits(model.AllocationStatus{ID: id, State: model.StateReserved}, CapacityLimits{Fleet: limit})
	}
	if err := reserve(first, "runner-1"); err != nil {
		t.Fatal(err)
	}

	// Holds are idempotent per repository and job, case-insensitively, and
	// are visible to every connection.
	if created, err := first.HoldHostedJob(hostedHold("Owner/Repo", 1, time.Hour)); err != nil || !created {
		t.Fatalf("first hold = %v, %v", created, err)
	}
	if created, err := second.HoldHostedJob(hostedHold("owner/repo", 1, time.Hour)); err != nil || created {
		t.Fatalf("repeated hold = %v, %v; want created=false", created, err)
	}
	if got, err := second.CountFleetActive(); err != nil || got != 2 {
		t.Fatalf("count = %d, %v; want 2 (runner + hold)", got, err)
	}

	// Hosted jobs are already queued at GitHub, so holds are recorded past
	// the limit; they then keep new reservations out.
	for id := int64(2); id <= 5; id++ {
		if _, err := second.HoldHostedJob(hostedHold("owner/repo", id, time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := first.CountFleetActive(); got != 6 {
		t.Fatalf("count = %d, want 6 with holds past the limit of %d", got, limit)
	}
	if err := reserve(second, "runner-2"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("reservation while hosted holds fill the fleet: %v", err)
	}

	// Completing hosted jobs frees slots one for one, across repositories.
	for id := int64(1); id <= 3; id++ {
		if released, err := first.ReleaseHostedJob("owner/repo", id); err != nil || !released {
			t.Fatalf("release %d = %v, %v", id, released, err)
		}
	}
	if released, err := first.ReleaseHostedJob("owner/repo", 1); err != nil || released {
		t.Fatalf("second release = %v, %v; want false", released, err)
	}
	if got, _ := second.CountFleetActive(); got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
	if err := reserve(second, "runner-2"); err != nil {
		t.Fatalf("reservation after hosted jobs finished: %v", err)
	}
	if err := reserve(first, "runner-3"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("fifth slot admitted: %v", err)
	}

	// A lost completed event cannot hold a slot forever.
	if _, err := first.HoldHostedJob(hostedHold("other/repo", 77, -time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, _ := second.CountFleetActive(); got != 4 {
		t.Fatalf("expired hold counted: %d", got)
	}
	if created, err := first.HoldHostedJob(hostedHold("other/repo", 77, time.Hour)); err != nil || !created {
		t.Fatalf("hold replacing an expired one = %v, %v", created, err)
	}

	// The listing used by the hosted-hold sweep returns every unexpired
	// hold, from any connection, and leaves expired ones out.
	if _, err := first.HoldHostedJob(hostedHold("other/repo", 78, -time.Second)); err != nil {
		t.Fatal(err)
	}
	holds, err := second.ListHostedHolds()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]HostedHold{}
	for _, hold := range holds {
		got[hold.Key] = hold
	}
	want := []string{HostedHoldKey("owner/repo", 4), HostedHoldKey("owner/repo", 5), HostedHoldKey("other/repo", 77)}
	if len(holds) != len(want) {
		t.Fatalf("listed holds = %+v, want keys %v", holds, want)
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			t.Fatalf("listed holds = %+v, missing %s", holds, key)
		}
	}
	if hold := got[HostedHoldKey("other/repo", 77)]; hold.Repository != "other/repo" || hold.JobID != 77 || hold.Pool != "shared-large" {
		t.Fatalf("listed hold fields = %+v", hold)
	}
}
