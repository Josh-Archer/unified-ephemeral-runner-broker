package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const cloudBuildTestAccount = "billingAccounts/AAAAAA-BBBBBB-CCCCCC"

func testCloudBuildWindow(now time.Time) CloudBuildWindow {
	return CloudBuildWindow{
		Account: cloudBuildTestAccount, ID: "issued-window",
		Opens: now.Add(-24 * time.Hour), Closes: now.Add(29 * 24 * time.Hour),
		Checked: now.Add(-time.Second), ProofExpiry: now.Add(time.Minute), AllowanceSeconds: 200,
	}
}

func testCloudBuildHold(id string, w CloudBuildWindow) CloudBuildHold {
	return CloudBuildHold{
		Attempt: id, Account: w.Account, WindowID: w.ID, RequestSHA: sha256.Sum256([]byte("fixture-only/" + id)),
		BillableSeconds: 100, QueueSeconds: 30,
	}
}

func TestCloudBuildDeadlineFailClosed(t *testing.T) {
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	w := testCloudBuildWindow(now)
	h := testCloudBuildHold("test", w)
	if got, err := cloudBuildDeadline(w, h, now); err != nil || !got.Equal(w.ProofExpiry) {
		t.Fatalf("wrong deadline %s, %v", got, err)
	}
	future := w
	future.Checked = now.Add(time.Second)
	short := w
	short.Closes = now.Add(130 * time.Second)
	short.Opens = short.Closes.Add(-30 * 24 * time.Hour)
	stale := w
	stale.ProofExpiry = now
	beyond := w
	beyond.ProofExpiry = now.Add(5 * time.Minute)
	foreign := w
	foreign.ID = "another-window"
	for _, blocked := range []CloudBuildWindow{future, short, stale, beyond, foreign} {
		if _, err := cloudBuildDeadline(blocked, h, now); !errors.Is(err, ErrCloudBuildClosed) {
			t.Fatalf("unexpected permit for invalid fixture: %v", err)
		}
	}
	h.RequestSHA = [32]byte{}
	if h.valid() {
		t.Fatal("empty request hash accepted")
	}
	if _, err := NewCloudBuildBudget(nil); !errors.Is(err, ErrCloudBuildClosed) {
		t.Fatal("missing durable database accepted")
	}
}

func openCloudBuildFixture(t *testing.T) (*sql.DB, *CloudBuildBudget, time.Time) {
	t.Helper()
	dsn := os.Getenv("UECB_TEST_CLOUD_BUILD_BUDGET_DSN")
	if dsn == "" {
		t.Skip("UECB_TEST_CLOUD_BUILD_BUDGET_DSN not set; use an isolated local PostgreSQL")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid disposable PostgreSQL configuration")
	}
	if cfg.Host != "127.0.0.1" || len(cfg.Fallbacks) != 0 || cfg.Database != "uecb_cloudbuild_test" {
		t.Fatal("integration requires a dedicated local PostgreSQL test database, no network fallback")
	}
	ctx := context.Background()
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("cloud_build_budget_test_%d", time.Now().UnixNano())
	if _, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	if _, err = db.ExecContext(ctx, CloudBuildBudgetSchema); err != nil {
		t.Fatal(err)
	}
	s, _ := NewCloudBuildBudget(db)
	var now time.Time
	if err = db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return db, s, now
}

func TestPostgresCloudBuildConcurrentCapAndClaim(t *testing.T) {
	db, s, now := openCloudBuildFixture(t)
	ctx := context.Background()
	w := testCloudBuildWindow(now)
	if err := s.OpenWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	otherStore, _ := NewCloudBuildBudget(db)
	holds := []CloudBuildHold{testCloudBuildHold("one", w), testCloudBuildHold("two", w), testCloudBuildHold("three", w)}
	var wg sync.WaitGroup
	results := make([]error, len(holds))
	for i := range holds {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			writer := s
			if i%2 == 0 {
				writer = otherStore
			}
			results[i] = writer.Reserve(ctx, holds[i])
		}(i)
	}
	wg.Wait()
	var winner CloudBuildHold
	success := 0
	for i, err := range results {
		if err == nil {
			success++
			winner = holds[i]
		} else if !errors.Is(err, ErrCloudBuildBudget) {
			t.Fatal(err)
		}
	}
	if success != 2 {
		t.Fatalf("want two durable holds, got %d", success)
	}
	if err := s.Reserve(ctx, winner); err != nil {
		t.Fatalf("identical reservation is not idempotent: %v", err)
	}
	changed := winner
	changed.RequestSHA = sha256.Sum256([]byte("new bytes"))
	if err := otherStore.Reserve(ctx, changed); !errors.Is(err, ErrCloudBuildConflict) {
		t.Fatalf("reserved identity changed: %v", err)
	}
	otherAccount := w
	otherAccount.Account = "billingAccounts/DDDDDD-EEEEEE-FFFFFF"
	if err := s.OpenWindow(ctx, otherAccount); err != nil {
		t.Fatal(err)
	}
	changed = winner
	changed.Account = otherAccount.Account
	if err := otherStore.Reserve(ctx, changed); !errors.Is(err, ErrCloudBuildConflict) {
		t.Fatalf("attempt can be reused under foreign account: %v", err)
	}
	for i, instance := range []*CloudBuildBudget{s, otherStore} {
		wg.Add(1)
		go func(i int, instance *CloudBuildBudget) {
			defer wg.Done()
			deadline, err := instance.Claim(ctx, winner)
			if err == nil && deadline.IsZero() {
				err = errors.New("claim did not produce a local deadline")
			}
			results[i] = err
		}(i, instance)
	}
	wg.Wait()
	if !((results[0] == nil && errors.Is(results[1], ErrCloudBuildClaimed)) ||
		(results[1] == nil && errors.Is(results[0], ErrCloudBuildClaimed))) {
		t.Fatalf("want a single successful claim, got %v", results[:2])
	}
	// A newly constructed store, even with no knowledge of a transport
	// result, must never obtain permission to send the same build again.
	restarted, _ := NewCloudBuildBudget(db)
	if _, err := restarted.Claim(ctx, winner); !errors.Is(err, ErrCloudBuildClaimed) {
		t.Fatalf("retry after crash was admitted: %v", err)
	}
}

func TestPostgresCloudBuildRefreshAndRollover(t *testing.T) {
	db, s, now := openCloudBuildFixture(t)
	ctx := context.Background()
	w := testCloudBuildWindow(now)
	if err := s.OpenWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	h := testCloudBuildHold("held", w)
	if err := s.Reserve(ctx, h); err != nil {
		t.Fatal(err)
	}
	overlap := w
	overlap.ID = "overlapping"
	if err := s.OpenWindow(ctx, overlap); !errors.Is(err, ErrCloudBuildConflict) {
		t.Fatalf("overlapping window minted capacity: %v", err)
	}
	shrink := w
	shrink.AllowanceSeconds = 99
	if err := s.OpenWindow(ctx, shrink); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, h); !errors.Is(err, ErrCloudBuildBudget) {
		t.Fatalf("claimed after provider allowance dropped: %v", err)
	}
	if err := s.OpenWindow(ctx, w); !errors.Is(err, ErrCloudBuildConflict) {
		t.Fatalf("old proof restored withdrawn allowance: %v", err)
	}
	// Model a previously claimed window through an isolated fixture write
	// rather than monkey-patching time in the production ledger.
	if _, err := db.Exec(`UPDATE uecb_cloud_build_holds SET phase='submitting';
UPDATE uecb_cloud_build_windows SET opens=clock_timestamp()-interval '30 days',
closes=clock_timestamp()-interval '1 minute', checked=clock_timestamp()-interval '2 hours',
proof_expiry=clock_timestamp()-interval '119 minutes'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, h); !errors.Is(err, ErrCloudBuildClosed) {
		t.Fatalf("expired proof granted a send: %v", err)
	}
	next := w
	next.ID = "next"
	next.Opens = now.Add(-30 * time.Second)
	next.Checked = now.Add(-time.Second)
	next.Closes = next.Opens.Add(30 * 24 * time.Hour)
	if err := s.OpenWindow(ctx, next); !errors.Is(err, ErrCloudBuildClosed) {
		t.Fatalf("unresolved submission was discarded at rollover: %v", err)
	}
}

func TestPostgresCloudBuildWorkerClaimIsSingleUse(t *testing.T) {
	_, s, now := openCloudBuildFixture(t)
	ctx := context.Background()
	w := testCloudBuildWindow(now)
	if err := s.OpenWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	a, b := testCloudBuildHold("worker-first", w), testCloudBuildHold("worker-second", w)
	for _, h := range []CloudBuildHold{a, b} {
		if err := s.Reserve(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	receipt := CloudBuildWorkerClaim{Hold: a,
		BuildName:     "projects/pilot-project/locations/us-central1/builds/22222222-2222-2222-2222-222222222222",
		WorkerSubject: "123456789012345678901", Expires: now.Add(20 * time.Second)}
	if err := s.ClaimCloudBuildWorker(ctx, receipt); !errors.Is(err, ErrCloudBuildClaimed) {
		t.Fatalf("unsubmitted: %v", err)
	}
	for _, h := range []CloudBuildHold{a, b} {
		if _, err := s.Claim(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	altered := receipt
	altered.Hold.RequestSHA = sha256.Sum256([]byte("wrong"))
	if err := s.ClaimCloudBuildWorker(ctx, altered); !errors.Is(err, ErrCloudBuildClaimed) {
		t.Fatalf("wrong digest: %v", err)
	}
	if err := s.ClaimCloudBuildWorker(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimCloudBuildWorker(ctx, receipt); !errors.Is(err, ErrCloudBuildClaimed) {
		t.Fatalf("replay: %v", err)
	}
	receipt.Hold = b
	if err := s.ClaimCloudBuildWorker(ctx, receipt); !errors.Is(err, ErrCloudBuildClaimed) {
		t.Fatalf("cross-attempt reuse: %v", err)
	}
}
