package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

func TestRollingDayStartGroupSharesConcurrentColdAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	open := func() *backendAdmission {
		t.Helper()
		f, err := store.NewFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return newBackendAdmission(f)
	}
	a := open()
	pool := model.PoolName("large")
	cfg := model.BackendConfig{RateLimit: model.RateLimitConfig{RollingDayStarts: 5, RollingDayStartGroup: "large-overflow"}}
	start := time.Unix(1785541200, 0)
	providers := []model.BackendName{model.BackendCloudRun, model.BackendCodeBuild, model.BackendAzureFunctions}
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			// Reservation happens before dispatch. No completion/result callback
			// is needed to consume it, including when a start is ambiguous.
			if a.allow(pool, providers[i%len(providers)], cfg, start, false, true).Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 5 {
		t.Fatalf("allowed %d combined starts, want 5", allowed.Load())
	}
	a = open()
	for _, name := range providers {
		if d := a.allow(pool, name, cfg, start.Add(23*time.Hour), false, false); d.Allowed || d.Reason != "rate-limited" {
			t.Fatalf("restart or preview bypassed group for %s: %+v", name, d)
		}
	}
	if d := a.allow(pool, model.BackendKubernetes, model.BackendConfig{}, start, false, true); !d.Allowed {
		t.Fatalf("local was blocked: %+v", d)
	}
	if d := a.allow("tiny", model.BackendCloudRun, cfg, start, false, true); !d.Allowed {
		t.Fatalf("different pool was blocked: %+v", d)
	}
	if d := a.allow(pool, model.BackendCloudRun, model.BackendConfig{RateLimit: model.RateLimitConfig{RollingDayStarts: 5}}, start, false, true); !d.Allowed {
		t.Fatalf("legacy per-backend key collided: %+v", d)
	}
	if d := a.allow(pool, model.BackendCloudRun, cfg, start.Add(24*time.Hour), false, true); !d.Allowed {
		t.Fatalf("expired reservations did not clear: %+v", d)
	}
}

func TestRollingDayStartGroupRejectsUnsafeAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allocations.json")
	f, err := store.NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a, now := newBackendAdmission(f), time.Now()
	cfg := model.BackendConfig{RateLimit: model.RateLimitConfig{RollingDayStarts: 5, RollingDayStartGroup: "large-overflow"}}
	if d := newBackendAdmission(nil).allow("large", model.BackendCloudRun, cfg, now, false, true); d.Allowed {
		t.Fatal("missing ledger allowed an allocation")
	}
	if d := a.allow("large", model.BackendCloudRun, cfg, now, true, true); d.Allowed {
		t.Fatal("warm path bypassed group")
	}
	if d := a.allow("large", model.BackendKubernetes, cfg, now, false, true); d.Allowed {
		t.Fatal("local backend entered a cloud group")
	}
	if err := os.WriteFile(path+".rolling-day-starts.json", []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if d := a.allow("large", model.BackendCloudRun, cfg, now, false, true); d.Allowed {
		t.Fatal("corrupt ledger allowed an allocation")
	}
}

type rollingGroupFailingProvider struct {
	testBackend
	calls *atomic.Int32
}

func (p rollingGroupFailingProvider) Provision(context.Context, model.AllocationRequest, model.AllocationStatus) (backend.ProvisionedRunner, error) {
	p.calls.Add(1)
	return backend.ProvisionedRunner{}, errors.New("fixture: provider acceptance unknown")
}

func TestRollingDayStartGroupServiceReservesBeforeDispatch(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: filepath.Join(t.TempDir(), "allocations.json")}
	pool := model.PoolName("large")
	target := model.BackendConfig{Enabled: true, Healthy: true, MaxRunners: 1, RateLimit: model.RateLimitConfig{
		RollingDayStarts: 5, RollingDayStartGroup: "large-overflow",
	}}
	clouds := []model.BackendName{model.BackendCloudRun, model.BackendCodeBuild}
	cfg.Pools = []model.PoolConfig{{Name: pool, Scheduler: "round-robin", Backends: map[model.BackendName]model.BackendConfig{
		clouds[0]: target, clouds[1]: target,
	}}}
	var calls atomic.Int32
	reg := backend.NewRegistry(
		rollingGroupFailingProvider{testBackend{name: clouds[0]}, &calls},
		rollingGroupFailingProvider{testBackend{name: clouds[1]}, &calls},
	)
	s := NewService(cfg, reg, nil)
	for i := range 5 {
		_, err := s.Allocate(context.Background(), model.AllocationRequest{Pool: pool, Backend: &clouds[i%len(clouds)]})
		if err == nil || err.Error() != "fixture: provider acceptance unknown" {
			t.Fatalf("attempt %d never reached fixture dispatch: %v", i+1, err)
		}
	}
	if _, err := s.Allocate(context.Background(), model.AllocationRequest{Pool: pool, Backend: &clouds[1]}); !errors.Is(err, ErrBackendRateLimited) {
		t.Fatalf("sixth attempt error = %v, want rate limited", err)
	}
	if calls.Load() != 5 {
		t.Fatalf("cloud dispatch was called %d times, want 5", calls.Load())
	}
}
