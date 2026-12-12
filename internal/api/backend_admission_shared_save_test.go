package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

// loadFailingStore fails the next N loads and passes saves through.
type loadFailingStore struct {
	inner     store.AdmissionStateStore
	failLoads int
}

func (s *loadFailingStore) LoadAdmissionState(ctx context.Context) (store.AdmissionStateDocument, error) {
	if s.failLoads > 0 {
		s.failLoads--
		return store.AdmissionStateDocument{}, errors.New("shared store unavailable")
	}
	return s.inner.LoadAdmissionState(ctx)
}

func (s *loadFailingStore) SaveAdmissionState(ctx context.Context, doc store.AdmissionStateDocument) error {
	return s.inner.SaveAdmissionState(ctx, doc)
}

func TestAdmissionSaveWithoutReadableDocumentKeepsBudgetCounters(t *testing.T) {
	mem := store.NewMemory()
	budgetKey := store.AdmissionKey(model.PoolLite, model.BackendEC2)
	doc, err := mem.LoadAdmissionState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	doc.Budgets[budgetKey] = store.AdmissionBudgetState{DailyUsed: 4, MonthlyUsed: 9}
	if err := mem.SaveAdmissionState(context.Background(), doc); err != nil {
		t.Fatal(err)
	}

	shared := &loadFailingStore{inner: mem}
	admission := newBackendAdmission(shared)
	cfg := model.BackendConfig{CircuitBreaker: model.CircuitBreakerConfig{Enabled: true, FailureThreshold: 1}}
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)

	shared.failLoads = 1
	if _, to, _ := admission.recordFailure(model.PoolLite, model.BackendEC2, cfg, backend.FailureReasonTimeout, now); to != circuitStateOpen {
		t.Fatalf("circuit should open locally, got %q", to)
	}
	after, _ := mem.LoadAdmissionState(context.Background())
	if got := after.Budgets[budgetKey]; got.DailyUsed != 4 || got.MonthlyUsed != 9 {
		t.Fatalf("admission save wiped budget counters: %+v", after.Budgets)
	}

	// Once the document is readable again, the next save writes the circuit
	// and still keeps the budgets.
	admission.recordFailure(model.PoolLite, model.BackendEC2, cfg, backend.FailureReasonTimeout, now.Add(time.Second))
	after, _ = mem.LoadAdmissionState(context.Background())
	if after.Circuits[budgetKey].State != circuitStateOpen {
		t.Fatalf("circuit not persisted after recovery: %+v", after.Circuits)
	}
	if got := after.Budgets[budgetKey]; got.DailyUsed != 4 {
		t.Fatalf("budgets lost after recovery: %+v", after.Budgets)
	}
}
