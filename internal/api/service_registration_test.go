package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

type registrationTestBackend struct {
	testBackend
	duringProvision func(model.AllocationStatus)
}

func (b registrationTestBackend) Provision(ctx context.Context, request model.AllocationRequest, status model.AllocationStatus) (backend.ProvisionedRunner, error) {
	b.duringProvision(status)
	return b.testBackend.Provision(ctx, request, status)
}

func registrationTestConfig(timeout time.Duration, capacity, circuitThreshold int) model.BrokerConfig {
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = timeout
	cfg.Broker.IdleTimeout = -1
	cfg.Broker.Queue.Enabled = true
	cfg.Pools = []model.PoolConfig{{
		Name:              model.PoolFull,
		WebhookLabels:     []string{"self-hosted", "uecb-full"},
		WebhookJobTimeout: time.Hour,
		Backends: map[model.BackendName]model.BackendConfig{
			model.BackendARC: {
				Enabled: true, Healthy: true, MaxRunners: capacity,
				CircuitBreaker: model.CircuitBreakerConfig{
					Enabled: true, FailureThreshold: circuitThreshold, EvaluationWindow: 10 * time.Minute,
					TripReasons: []string{backend.FailureReasonWaitTimeout},
				},
			},
		},
	}}
	return cfg
}

func TestRegistrationDeadlineStartsAfterQueuedAllocationLaunch(t *testing.T) {
	const registrationTimeout = 5 * time.Minute
	cfg := registrationTestConfig(registrationTimeout, 1, 1)
	cfg.Broker.StateStore.Type = store.TypeFile
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second).Add(-37 * time.Minute)
	path := filepath.Join(t.TempDir(), "state.json")
	state, err := store.NewFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var svc *Service
	runner := registrationTestBackend{testBackend: testBackend{name: model.BackendARC}, duringProvision: func(status model.AllocationStatus) {
		if status.Request.WorkflowJobID == 0 {
			return
		}
		now = now.Add(2 * time.Minute)
		if swept := svc.SweepExpired(now); swept != 0 {
			t.Fatalf("swept %d allocations while the queued allocation was provisioning", swept)
		}
	}}
	registry := backend.NewRegistry(runner)
	svc = NewServiceWithStore(cfg, registry, nil, state)
	svc.now = func() time.Time { return now }
	observer := &recordingObserver{}
	svc.SetObserver(observer)

	occupied, err := svc.Allocate(ctx, model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	queued, created, err := svc.AllocateForWorkflowJob(ctx, cfg.Pools[0], 291, "my-org/home", cfg.Pools[0].WebhookLabels)
	if err != nil || !created || queued.State != model.StatePending || queued.ReadyAt != nil {
		t.Fatalf("queue workflow job: status=%+v created=%t err=%v", queued, created, err)
	}

	now = now.Add(35 * time.Minute)
	// Release the occupied slot after the queue has waited long enough for
	// the old creation-based registration deadline to have elapsed.
	if _, _, err := svc.Claim(ctx, occupied.ID); err != nil {
		t.Fatal(err)
	}
	if swept := svc.SweepExpired(now); swept != 0 {
		t.Fatalf("swept %d allocations while the workflow job was queued", swept)
	}
	if _, _, err := svc.Complete(ctx, occupied.ID, completionRequest{State: "completed"}); err != nil {
		t.Fatal(err)
	}
	if n := svc.ReconcileQueue(ctx, now); n != 1 {
		t.Fatalf("reconciled %d queued allocations, want 1", n)
	}
	launched, ok := svc.Get(queued.ID)
	if !ok || launched.State != model.StateReady || launched.ReadyAt == nil || !launched.ReadyAt.Equal(now) ||
		!launched.CreatedAt.Equal(queued.CreatedAt) || now.Sub(launched.CreatedAt) != 37*time.Minute {
		t.Fatalf("expected the same allocation to launch after 37m, got %+v", launched)
	}
	if len(observer.expiredEvents) != 0 || len(svc.regPenalties.m) != 0 ||
		svc.admission.circuitDetail(model.PoolFull, model.BackendARC).State != circuitStateClosed {
		t.Fatalf("queue wait produced expiry events %v or backend failures", observer.expiredEvents)
	}

	reopened, err := store.NewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	svc = NewServiceWithStore(cfg, registry, nil, reopened)
	svc.now = func() time.Time { return now }
	svc.SetObserver(observer)
	restarted, ok := svc.Get(queued.ID)
	if !ok || restarted.State != model.StateReady || restarted.ReadyAt == nil || !restarted.ReadyAt.Equal(now) {
		t.Fatalf("broker restart lost the launch timestamp or expired the allocation: %+v", restarted)
	}
	now = now.Add(registrationTimeout - time.Second)
	if swept := svc.SweepExpired(now); swept != 0 {
		t.Fatalf("swept %d allocations before the full post-launch budget elapsed", swept)
	}
	if len(observer.expiredEvents) != 0 || len(svc.regPenalties.m) != 0 ||
		svc.admission.circuitDetail(model.PoolFull, model.BackendARC).State != circuitStateClosed {
		t.Fatalf("backend penalized before the post-launch registration deadline: %v", observer.expiredEvents)
	}
	if _, found, err := svc.Register(ctx, queued.ID); err != nil || !found {
		t.Fatalf("register runner from queued workflow: found=%v err=%v", found, err)
	}
	claimed, found, err := svc.ClaimWorkflowJob(ctx, 291, launched.RunnerLabel, cfg.Pools[0].WebhookLabels)
	if err != nil || !found || claimed.ID != queued.ID || !claimed.IsClaimed() {
		t.Fatalf("claim queued workflow: status=%+v found=%v err=%v", claimed, found, err)
	}
	if swept := svc.SweepExpired(now.Add(time.Second)); swept != 0 || len(observer.expiredEvents) != 0 {
		t.Fatalf("runner from queued workflow expired after claim: %v", observer.expiredEvents)
	}
}

type registrationSweepStore struct {
	store.Store
	afterList func()
}

func (s *registrationSweepStore) List() []model.AllocationStatus {
	statuses := s.Store.List()
	if s.afterList != nil {
		afterList := s.afterList
		s.afterList = nil
		afterList()
	}
	return statuses
}

func TestRegistrationExpiryPreservesRunnerEvidence(t *testing.T) {
	for _, event := range []string{"register", "claim", "workflow_claim"} {
		for _, timing := range []string{"during_provision", "after_sweep_snapshot"} {
			t.Run(event+"/"+timing, func(t *testing.T) {
				ctx := context.Background()
				now := time.Now()
				state := &registrationSweepStore{Store: store.NewMemory()}
				var svc *Service
				recordEvidence := func(status model.AllocationStatus) {
					var err error
					var found bool
					switch event {
					case "register":
						_, found, err = svc.Register(ctx, status.ID)
					case "claim":
						_, found, err = svc.Claim(ctx, status.ID)
					case "workflow_claim":
						_, found, err = svc.ClaimWorkflowJob(ctx, 291, status.RunnerLabel, nil)
					}
					if err != nil || !found {
						t.Fatalf("record %s: found=%v err=%v", event, found, err)
					}
				}
				runner := registrationTestBackend{testBackend: testBackend{name: model.BackendARC}, duringProvision: func(status model.AllocationStatus) {
					if timing == "during_provision" {
						recordEvidence(status)
					}
				}}
				cfg := registrationTestConfig(5*time.Minute, 1, 1)
				svc = NewServiceWithStore(cfg, backend.NewRegistry(runner), nil, state)
				svc.now = func() time.Time { return now }
				observer := &recordingObserver{}
				svc.SetObserver(observer)
				status, err := svc.Allocate(ctx, model.AllocationRequest{
					Pool: model.PoolFull, JobTimeout: time.Hour, WorkflowJobID: 291,
				})
				if err != nil || status.State != model.StateReady {
					t.Fatalf("allocate: status=%+v err=%v", status, err)
				}
				if timing == "after_sweep_snapshot" {
					state.afterList = func() { recordEvidence(status) }
				}
				now = now.Add(6 * time.Minute)
				if swept := svc.SweepExpired(now); swept != 0 {
					t.Fatalf("swept %d allocations with runner evidence: %v", swept, observer.expiredEvents)
				}
				current, ok := svc.Get(status.ID)
				if !ok || current.State != model.StateReady || !current.IsRegistered() || current.IsClaimed() != (event != "register") {
					t.Fatalf("missing runner evidence for %s: %+v", event, current)
				}
				if event == "workflow_claim" && executionJob(current) != 291 {
					t.Fatalf("missing workflow execution binding: %+v", current)
				}
			})
		}
	}
}

func TestRegistrationExpiryCountsFailuresOnlyAtSixtySeconds(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		registrationTimeout, jobTimeout, sweepAfter time.Duration
		reason                                      string
		wantFailure                                 bool
	}{
		{"early registration timeout", 30 * time.Second, time.Hour, 59 * time.Second, "unregistered", false},
		{"early job timeout", time.Hour, 30 * time.Second, 59 * time.Second, "job_timeout", false},
		{"registration timeout at sixty seconds", time.Minute, time.Hour, time.Minute, "unregistered", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := registrationTestConfig(tc.registrationTimeout, registrationExpiryThreshold, registrationExpiryThreshold)
			svc := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
			now := time.Now()
			svc.now = func() time.Time { return now }
			observer := &recordingObserver{}
			svc.SetObserver(observer)
			for range registrationExpiryThreshold {
				if _, err := svc.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: tc.jobTimeout}); err != nil {
					t.Fatal(err)
				}
			}

			now = now.Add(tc.sweepAfter)
			if swept := svc.SweepExpired(now); swept != registrationExpiryThreshold {
				t.Fatalf("swept %d allocations, want %d", swept, registrationExpiryThreshold)
			}
			for _, expiry := range observer.expiredEvents {
				if expiry != "full:arc:"+tc.reason {
					t.Fatalf("unexpected expiry event %s, want reason %s", expiry, tc.reason)
				}
			}
			if got := len(observer.expiredEvents); got != registrationExpiryThreshold {
				t.Fatalf("observed %d expiries, want %d", got, registrationExpiryThreshold)
			}
			if got := svc.registrationPenalized(model.PoolFull, model.BackendARC, now); got != tc.wantFailure {
				t.Fatalf("registration penalized = %v, want %v", got, tc.wantFailure)
			}
			if !tc.wantFailure && len(svc.regPenalties.m) != 0 {
				t.Fatal("early expiry counted toward the registration penalty")
			}
			if detail := svc.admission.circuitDetail(model.PoolFull, model.BackendARC); (detail.State == circuitStateOpen) != tc.wantFailure {
				t.Fatalf("circuit state = %s, want open = %v", detail.State, tc.wantFailure)
			}
		})
	}
}

func TestRegistrationTimeoutDefaultAndOverrides(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		broker, pool, backend, request, want time.Duration
	}{
		{"unset", 0, 0, 0, 0, 20 * time.Minute},
		{"broker", 18 * time.Minute, 0, 0, 0, 18 * time.Minute},
		{"pool", 18 * time.Minute, 16 * time.Minute, 0, 0, 16 * time.Minute},
		{"backend", 18 * time.Minute, 16 * time.Minute, 14 * time.Minute, 0, 14 * time.Minute},
		{"request", 18 * time.Minute, 16 * time.Minute, 14 * time.Minute, 12 * time.Minute, 12 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := registrationTestConfig(tc.broker, 1, 1)
			cfg.Pools[0].RegistrationTimeout = tc.pool
			b := cfg.Pools[0].Backends[model.BackendARC]
			b.RegistrationTimeout = tc.backend
			cfg.Pools[0].Backends[model.BackendARC] = b
			svc := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
			now := time.Now()
			svc.now = func() time.Time { return now }
			if _, err := svc.Allocate(context.Background(), model.AllocationRequest{
				Pool: model.PoolFull, JobTimeout: time.Hour, RegistrationTimeout: tc.request,
			}); err != nil {
				t.Fatal(err)
			}
			if swept := svc.SweepExpired(now.Add(tc.want - time.Second)); swept != 0 {
				t.Fatalf("swept %d allocations before the %s deadline", swept, tc.want)
			}
			if swept := svc.SweepExpired(now.Add(tc.want)); swept != 1 {
				t.Fatalf("swept %d allocations at the %s deadline, want 1", swept, tc.want)
			}
		})
	}
}

func TestRegistrationDeadlineForLegacyReadyAllocation(t *testing.T) {
	cfg := registrationTestConfig(5*time.Minute, 1, 1)
	state := store.NewMemory()
	now := time.Now()
	legacy := model.AllocationStatus{
		ID: "legacy-ready", Pool: model.PoolFull, SelectedBackend: model.BackendARC,
		State: model.StateReady, CreatedAt: now.Add(-35 * time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	if err := state.Save(legacy); err != nil {
		t.Fatal(err)
	}

	svc := NewServiceWithStore(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil, state)
	observer := &recordingObserver{}
	svc.SetObserver(observer)
	if current, ok := svc.Get(legacy.ID); !ok || current.State != model.StateReady {
		t.Fatalf("restart expired a legacy allocation without a launch timestamp: %+v", current)
	}
	if swept := svc.SweepExpired(now); swept != 0 {
		t.Fatalf("swept %d legacy allocations by queue age", swept)
	}
	if swept := svc.SweepExpired(legacy.ExpiresAt); swept != 1 {
		t.Fatalf("swept %d legacy allocations at the job deadline, want 1", swept)
	}
	if len(observer.expiredEvents) != 1 || observer.expiredEvents[0] != "full:arc:job_timeout" {
		t.Fatalf("legacy allocation should expire by job timeout, got %v", observer.expiredEvents)
	}
}
