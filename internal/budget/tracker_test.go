package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

func TestAllowSkipsWhenDailyBudgetExceeded(t *testing.T) {
	tracker := NewTracker(nil)
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 2}
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 2; i++ {
		if d := tracker.Allow(model.PoolLite, model.BackendLambda, cfg, now); !d.Allowed {
			t.Fatalf("allocation %d should be allowed, got %+v", i+1, d)
		}
		tracker.Record(model.PoolLite, model.BackendLambda, cfg, now)
	}

	decision := tracker.Allow(model.PoolLite, model.BackendLambda, cfg, now)
	if decision.Allowed {
		t.Fatalf("expected daily budget exceeded, got %+v", decision)
	}
	if decision.Reason != "daily-budget-exceeded" {
		t.Fatalf("reason = %q, want daily-budget-exceeded", decision.Reason)
	}
	if decision.DailyUsed != 2 || decision.DailyLimit != 2 {
		t.Fatalf("usage = %d/%d, want 2/2", decision.DailyUsed, decision.DailyLimit)
	}
}

func TestAllowSkipsWhenMonthlyBudgetExceeded(t *testing.T) {
	tracker := NewTracker(nil)
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsMonthly: 1}
	now := time.Date(2026, 7, 15, 8, 0, 0, 0, time.UTC)

	tracker.Record(model.PoolLite, model.BackendCodeBuild, cfg, now)
	decision := tracker.Allow(model.PoolLite, model.BackendCodeBuild, cfg, now)
	if decision.Allowed || decision.Reason != "monthly-budget-exceeded" {
		t.Fatalf("expected monthly budget exceeded, got %+v", decision)
	}
}

func TestDailyWindowResetsAtUTCMidnight(t *testing.T) {
	tracker := NewTracker(nil)
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 1}
	day1 := time.Date(2026, 7, 28, 23, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC)

	tracker.Record(model.PoolLite, model.BackendEC2, cfg, day1)
	if d := tracker.Allow(model.PoolLite, model.BackendEC2, cfg, day1); d.Allowed {
		t.Fatalf("same day should be blocked after recording")
	}
	if d := tracker.Allow(model.PoolLite, model.BackendEC2, cfg, day2); !d.Allowed {
		t.Fatalf("next UTC day should reset daily budget, got %+v", d)
	}
}

func TestDisabledBudgetAlwaysAllows(t *testing.T) {
	tracker := NewTracker(nil)
	cfg := model.BudgetConfig{Enabled: false, MaxAllocationsDaily: 1}
	now := time.Now().UTC()
	tracker.Record(model.PoolLite, model.BackendLambda, cfg, now)
	if d := tracker.Allow(model.PoolLite, model.BackendLambda, cfg, now); !d.Allowed {
		t.Fatalf("disabled budget must allow: %+v", d)
	}
}

func TestSharedAdmissionStatePersistsBudget(t *testing.T) {
	mem := store.NewMemory()
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 1}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)

	first := NewTracker(mem)
	first.Record(model.PoolLite, model.BackendAzureFunctions, cfg, now)

	second := NewTracker(mem)
	decision := second.Allow(model.PoolLite, model.BackendAzureFunctions, cfg, now)
	if decision.Allowed {
		t.Fatalf("shared state should mark budget exceeded, got %+v", decision)
	}
}

type fixedSource struct {
	daily, monthly int
}

func (f fixedSource) Usage(context.Context, model.PoolName, model.BackendName) (int, int, bool) {
	return f.daily, f.monthly, true
}

func TestExternalSourceOverridesLocalUsage(t *testing.T) {
	tracker := NewTracker(nil)
	tracker.SetSource(fixedSource{daily: 5, monthly: 0})
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 5}
	now := time.Now().UTC()

	decision := tracker.Allow(model.PoolLite, model.BackendLambda, cfg, now)
	if decision.Allowed || decision.Reason != "daily-budget-exceeded" {
		t.Fatalf("external source should block, got %+v", decision)
	}
}

func TestCostClassDefaultsAndOverride(t *testing.T) {
	if got := CostClass(model.BackendARC, model.BackendConfig{}); got != 10 {
		t.Fatalf("arc default cost = %d, want 10", got)
	}
	if got := CostClass(model.BackendEC2, model.BackendConfig{}); got != 90 {
		t.Fatalf("ec2 default cost = %d, want 90", got)
	}
	if got := CostClass(model.BackendEC2, model.BackendConfig{CostClass: 5}); got != 5 {
		t.Fatalf("override cost = %d, want 5", got)
	}
}

func TestEstimatedUnitCost(t *testing.T) {
	if got := EstimatedUnitCost(model.BackendARC, model.BackendConfig{}); got != 10 {
		t.Fatalf("arc default unit cost = %v, want 10", got)
	}
	if got := EstimatedUnitCost(model.BackendEC2, model.BackendConfig{CostClass: 5}); got != 5 {
		t.Fatalf("cost class unit cost = %v, want 5", got)
	}
	cfg := model.BackendConfig{CostClass: 90, EstimatedCostPerAllocation: 0.5}
	if got := EstimatedUnitCost(model.BackendEC2, cfg); got != 0.5 {
		t.Fatalf("explicit unit cost = %v, want 0.5", got)
	}
	cfg.EstimatedCostPerAllocation = 0
	if got := EstimatedUnitCost(model.BackendEC2, cfg); got != 90 {
		t.Fatalf("zero explicit unit cost = %v, want cost class 90", got)
	}
}

func TestFreeSlots(t *testing.T) {
	cfg := model.BackendConfig{Enabled: true, Healthy: true, MaxRunners: 3}
	if got := FreeSlots(cfg, 1); got != 2 {
		t.Fatalf("free = %d, want 2", got)
	}
	if got := FreeSlots(cfg, 3); got != 0 {
		t.Fatalf("full free = %d, want 0", got)
	}
}

func TestNamedKubernetesTargetHasLocalCost(t *testing.T) {
	cfg := model.BackendConfig{Driver: "kubernetes"}
	if got := CostClass("kubernetes-desktop", cfg); got != CostClass(model.BackendKubernetes, model.BackendConfig{}) {
		t.Fatalf("named target cost=%d", got)
	}
	cfg.CostClass = 99
	if got := CostClass("kubernetes-desktop", cfg); got != 99 {
		t.Fatalf("explicit target cost ignored: %d", got)
	}
}

// flakyStore wraps the memory store and fails the next N loads or saves.
type flakyStore struct {
	inner     store.AdmissionStateStore
	failSaves int
	failLoads int
}

var errFlaky = errors.New("shared store unavailable")

func (f *flakyStore) LoadAdmissionState(ctx context.Context) (store.AdmissionStateDocument, error) {
	if f.failLoads > 0 {
		f.failLoads--
		return store.AdmissionStateDocument{}, errFlaky
	}
	return f.inner.LoadAdmissionState(ctx)
}

func (f *flakyStore) SaveAdmissionState(ctx context.Context, doc store.AdmissionStateDocument) error {
	if f.failSaves > 0 {
		f.failSaves--
		return errFlaky
	}
	return f.inner.SaveAdmissionState(ctx, doc)
}

func TestFailedSharedSaveIsNotUndoneByNextReload(t *testing.T) {
	shared := &flakyStore{inner: store.NewMemory()}
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 2}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	tracker := NewTracker(shared)

	tracker.Record(model.PoolLite, model.BackendEC2, cfg, now)
	shared.failSaves = 1
	tracker.Record(model.PoolLite, model.BackendEC2, cfg, now)

	decision := tracker.Allow(model.PoolLite, model.BackendEC2, cfg, now)
	if decision.Allowed || decision.DailyUsed != 2 {
		t.Fatalf("both recorded allocations must count after a failed save, got %+v", decision)
	}

	// The next successful save writes the count the failed one missed.
	other := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 5}
	tracker.Record(model.PoolLite, model.BackendGCE, other, now)
	restarted := NewTracker(shared)
	if d := restarted.Snapshot(model.PoolLite, model.BackendEC2, cfg, now); d.DailyUsed != 2 {
		t.Fatalf("shared state after recovery = %+v, want 2 daily", d)
	}
}

func TestLaggingSharedStateDoesNotLowerLocalCount(t *testing.T) {
	mem := store.NewMemory()
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 3, MaxAllocationsMonthly: 10}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	tracker := NewTracker(mem)
	for i := 0; i < 3; i++ {
		tracker.Record(model.PoolLite, model.BackendCodeBuild, cfg, now)
	}

	// An older writer saves a document that still shows one allocation today.
	key := store.AdmissionKey(model.PoolLite, model.BackendCodeBuild)
	doc, err := mem.LoadAdmissionState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	doc.Budgets[key] = store.AdmissionBudgetState{
		DailyWindowStart:   utcDayStart(now),
		DailyUsed:          1,
		MonthlyWindowStart: utcMonthStart(now),
		MonthlyUsed:        1,
	}
	if err := mem.SaveAdmissionState(context.Background(), doc); err != nil {
		t.Fatal(err)
	}

	decision := tracker.Allow(model.PoolLite, model.BackendCodeBuild, cfg, now)
	if decision.Allowed || decision.DailyUsed != 3 || decision.MonthlyUsed != 3 {
		t.Fatalf("lagging shared state lowered the count: %+v", decision)
	}
}

func TestSharedStateFromAnotherReplicaRaisesLocalCount(t *testing.T) {
	mem := store.NewMemory()
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 3}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	a := NewTracker(mem)
	b := NewTracker(mem)
	a.Record(model.PoolLite, model.BackendLambda, cfg, now)
	b.Record(model.PoolLite, model.BackendLambda, cfg, now)
	a.Record(model.PoolLite, model.BackendLambda, cfg, now)

	if d := b.Allow(model.PoolLite, model.BackendLambda, cfg, now); d.Allowed || d.DailyUsed != 3 {
		t.Fatalf("replica b should see 3 allocations, got %+v", d)
	}
}

func TestNewerSharedWindowReplacesLocalAndOlderIsIgnored(t *testing.T) {
	mem := store.NewMemory()
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 2}
	day1 := time.Date(2026, 7, 28, 23, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 7, 29, 1, 0, 0, 0, time.UTC)
	key := store.AdmissionKey(model.PoolLite, model.BackendEC2)

	tracker := NewTracker(mem)
	tracker.Record(model.PoolLite, model.BackendEC2, cfg, day1)
	tracker.Record(model.PoolLite, model.BackendEC2, cfg, day1)

	doc, _ := mem.LoadAdmissionState(context.Background())
	doc.Budgets[key] = store.AdmissionBudgetState{DailyWindowStart: utcDayStart(day2), DailyUsed: 1}
	_ = mem.SaveAdmissionState(context.Background(), doc)
	if d := tracker.Allow(model.PoolLite, model.BackendEC2, cfg, day2); !d.Allowed || d.DailyUsed != 1 {
		t.Fatalf("newer shared window should replace local day-1 count, got %+v", d)
	}

	// A stale writer puts yesterday's window back; today's count stays.
	doc, _ = mem.LoadAdmissionState(context.Background())
	doc.Budgets[key] = store.AdmissionBudgetState{DailyWindowStart: utcDayStart(day1), DailyUsed: 2}
	_ = mem.SaveAdmissionState(context.Background(), doc)
	if d := tracker.Allow(model.PoolLite, model.BackendEC2, cfg, day2); !d.Allowed || d.DailyUsed != 1 {
		t.Fatalf("older shared window must be ignored, got %+v", d)
	}
}

func TestUnreadableSharedStateDoesNotWipeAdmissionState(t *testing.T) {
	mem := store.NewMemory()
	key := store.AdmissionKey(model.PoolLite, model.BackendEC2)
	doc, _ := mem.LoadAdmissionState(context.Background())
	doc.Circuits[key] = store.AdmissionCircuitState{State: "open"}
	if err := mem.SaveAdmissionState(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	shared := &flakyStore{inner: mem}
	tracker := NewTracker(shared)
	cfg := model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 5}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)

	// Record reloads once (fails, keeps local) and loads again before saving.
	shared.failLoads = 2
	tracker.Record(model.PoolLite, model.BackendEC2, cfg, now)
	after, _ := mem.LoadAdmissionState(context.Background())
	if after.Circuits[key].State != "open" {
		t.Fatalf("budget save without a readable document wiped circuit state: %+v", after.Circuits)
	}
	if d := tracker.Snapshot(model.PoolLite, model.BackendEC2, cfg, now); d.DailyUsed != 1 {
		t.Fatalf("local count lost: %+v", d)
	}
}
