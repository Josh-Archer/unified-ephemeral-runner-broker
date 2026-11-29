package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	azurebackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/azurefunctions"
	azurevmbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/azurevm"
	cloudbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/cloudrun"
	codebuildbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/codebuild"
	desktopbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/desktop"
	ec2backend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/ec2"
	gcebackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/gce"
	lambdabackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/lambda"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/capacity"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/scheduler"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"
)

type testBackend struct {
	name model.BackendName
}

type failingBackend struct {
	testBackend
	err error
}

type probeBackend struct {
	testBackend
	errs []error
}

type missingSecretReader struct{}

type recordingLifecycleNotifier struct {
	statuses []model.AllocationStatus
}

func (n *recordingLifecycleNotifier) Notify(status model.AllocationStatus) {
	n.statuses = append(n.statuses, status)
}

func (missingSecretReader) ReadSecret(context.Context, string) (map[string]string, error) {
	return nil, errors.New("secret not found")
}

func TestNotifyLifecycleTransitionIncludesQuarantined(t *testing.T) {
	notifier := &recordingLifecycleNotifier{}
	service := &Service{lifecycle: notifier}
	status := model.AllocationStatus{ID: "alloc-quarantined", State: model.StateQuarantined}

	service.notifyLifecycleTerminal(status)

	if len(notifier.statuses) != 1 || notifier.statuses[0].ID != status.ID || notifier.statuses[0].State != status.State {
		t.Fatalf("notified statuses = %+v, want quarantined status", notifier.statuses)
	}
}

func (b testBackend) Name() model.BackendName {
	return b.name
}

func (b testBackend) Provision(_ context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	return backend.ProvisionedRunner{
		RunnerLabel: backend.DefaultRunnerLabel(b.name, allocation.ID),
		Metadata: map[string]string{
			"pool":        string(request.Pool),
			"provisioner": fmt.Sprintf("test-%s", b.name),
		},
	}, nil
}

func (b failingBackend) Provision(context.Context, model.AllocationRequest, model.AllocationStatus) (backend.ProvisionedRunner, error) {
	return backend.ProvisionedRunner{}, b.err
}

func (b *probeBackend) Probe(context.Context, model.PoolConfig, model.BackendConfig) error {
	if len(b.errs) == 0 {
		return nil
	}
	err := b.errs[0]
	b.errs = b.errs[1:]
	return err
}

type testCleanupBackend struct {
	testBackend
	failCleanup  bool
	cleanupSeen  *bool
	cleanupCount *int
	lastCleanup  *model.AllocationStatus
	cleanupMu    sync.Mutex
}

func (b *testCleanupBackend) Cleanup(_ context.Context, status model.AllocationStatus) error {
	b.cleanupMu.Lock()
	defer b.cleanupMu.Unlock()
	if b.cleanupSeen != nil {
		*b.cleanupSeen = true
	}
	if b.cleanupCount != nil {
		*b.cleanupCount++
	}
	if b.lastCleanup != nil {
		*b.lastCleanup = status
	}
	if !b.failCleanup {
		return nil
	}
	return errors.New("cleanup failed")
}

// blockingProvisionBackend holds Provision until release is closed (or ctx done).
// Used to reproduce cancel-during-provision races.
type blockingProvisionBackend struct {
	testBackend
	entered      chan struct{}
	release      chan struct{}
	cleanupCount int
	lastCleanup  model.AllocationStatus
	mu           sync.Mutex
}

func (b *blockingProvisionBackend) Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	if b.entered != nil {
		select {
		case <-b.entered:
			// already signaled
		default:
			close(b.entered)
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return backend.ProvisionedRunner{}, ctx.Err()
		}
	}
	return b.testBackend.Provision(ctx, request, allocation)
}

func (b *blockingProvisionBackend) Cleanup(_ context.Context, status model.AllocationStatus) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cleanupCount++
	b.lastCleanup = status
	return nil
}

type countingBackend struct {
	testBackend
	provisionCount int
	lastAllocation model.AllocationStatus
}

func (b *countingBackend) Provision(_ context.Context, _ model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	b.provisionCount++
	b.lastAllocation = allocation
	return backend.ProvisionedRunner{
		RunnerLabel: backend.DefaultRunnerLabel(b.name, allocation.ID),
		Metadata: map[string]string{
			"provisioned_by": string(b.name),
		},
	}, nil
}

type sequenceBackend struct {
	testBackend
	errs []error
}

func (b *sequenceBackend) Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	if len(b.errs) > 0 {
		err := b.errs[0]
		b.errs = b.errs[1:]
		if err != nil {
			return backend.ProvisionedRunner{}, err
		}
	}
	return b.testBackend.Provision(ctx, request, allocation)
}

func newServiceWithCountingBackend(mutator func(*model.PoolConfig), counting *countingBackend) *Service {
	cfg := config.Default()
	for index := range cfg.Pools {
		if mutator != nil {
			mutator(&cfg.Pools[index])
		}
	}

	return NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
			testBackend{name: model.BackendAzureVM},
			testBackend{name: model.BackendEC2},
			testBackend{name: model.BackendGCE},
			// Last write wins. Warm tests name the counting backend after a
			// static entry (ec2, gce); registering it last keeps the counter.
			counting,
		),
		nil,
	)
}

func newService() *Service {
	return newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
}

func newServiceWithConfig(mutator func(*model.PoolConfig)) *Service {
	cfg := config.Default()
	for index := range cfg.Pools {
		if mutator != nil {
			mutator(&cfg.Pools[index])
		}
	}

	return NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
			testBackend{name: model.BackendAzureVM},
			testBackend{name: model.BackendEC2},
			testBackend{name: model.BackendGCE},
		),
		nil,
	)
}

func newServiceWithBrokerConfig(mutator func(*model.BrokerConfig)) *Service {
	cfg := config.Default()
	if mutator != nil {
		mutator(&cfg)
	}
	return NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
			testBackend{name: model.BackendAzureVM},
			testBackend{name: model.BackendEC2},
			testBackend{name: model.BackendGCE},
		),
		nil,
	)
}

func TestFileStoreRehydratesSchedulerCapacity(t *testing.T) {
	statePath := t.TempDir() + "/allocations.json"
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: statePath}
	cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
		Enabled:    true,
		Healthy:    true,
		MaxRunners: 1,
		Template:   "arc-full",
	}

	first := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	if err := first.Health(context.Background()); err != nil {
		t.Fatalf("first service health: %v", err)
	}
	allocation, err := first.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if allocation.State != model.StateReady {
		t.Fatalf("expected ready allocation, got %s", allocation.State)
	}

	restarted := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	if err := restarted.Health(context.Background()); err != nil {
		t.Fatalf("restarted service health: %v", err)
	}
	if _, err := restarted.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute}); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected persisted active allocation to consume capacity, got %v", err)
	}
}

// recordingRestartObserver captures restart-orphan metrics for tests.
type recordingRestartObserver struct {
	noopObserver
	stateLoss   []string
	orphanCalls []struct {
		backend model.BackendName
		reason  string
		count   int
	}
}

func (o *recordingRestartObserver) ObserveProcessLocalStateLoss(storeType string) {
	o.stateLoss = append(o.stateLoss, storeType)
}

func (o *recordingRestartObserver) ObserveRestartOrphans(backend model.BackendName, reason string, count int) {
	o.orphanCalls = append(o.orphanCalls, struct {
		backend model.BackendName
		reason  string
		count   int
	}{backend: backend, reason: reason, count: count})
}

func TestMemoryStoreRestartLosesInFlightAllocations(t *testing.T) {
	// Chaos-style drill: allocate under in-memory store, simulate process
	// restart with a new Service, and assert the prior ready runner is gone so
	// capacity is free again (the core failure mode of non-HA memory).
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: store.TypeMemory}
	cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
		Enabled:    true,
		Healthy:    true,
		MaxRunners: 1,
		Template:   "arc-full",
	}

	first := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	observer := &recordingRestartObserver{}
	first.SetObserver(observer)

	allocation, err := first.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if allocation.State != model.StateReady {
		t.Fatalf("expected ready, got %s", allocation.State)
	}

	// "Restart": brand-new memory store, no shared state.
	restarted := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	restartObserver := &recordingRestartObserver{}
	restarted.SetObserver(restartObserver)
	// Observer is attached after construction; re-run reconcile under the recorder.
	if err := restarted.reconcileRestartOrphans(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(restartObserver.stateLoss) != 1 || restartObserver.stateLoss[0] != store.TypeMemory {
		t.Fatalf("expected process-local memory state-loss metric, got %#v", restartObserver.stateLoss)
	}
	if _, ok := restarted.Get(allocation.ID); ok {
		t.Fatal("memory restart must forget prior allocation ids")
	}
	// Capacity free again (over-admit risk without capacity-gap holds).
	second, err := restarted.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if err != nil {
		t.Fatalf("expected capacity free after memory restart, got %v", err)
	}
	if second.ID == allocation.ID {
		t.Fatal("expected a new allocation id after memory restart")
	}
}

func TestFileStoreRestartMidAllocateQuarantinesAndCleansUp(t *testing.T) {
	statePath := t.TempDir() + "/allocations.json"
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: statePath}
	cfg.Broker.OrphanCleanup.Enabled = true
	cfg.Broker.OrphanCleanup.QuarantineTTL = 10 * time.Minute
	cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
		Enabled:    true,
		Healthy:    true,
		MaxRunners: 1,
		Template:   "arc-full",
	}

	cleanupSeen := false
	writerBackend := &testCleanupBackend{
		testBackend: testBackend{name: model.BackendARC},
		cleanupSeen: &cleanupSeen,
	}
	writer := NewService(cfg, backend.NewRegistry(writerBackend), nil)
	// Simulate crash after Save(reserved) and after Provision returned a label
	// that never made it into the ready Save.
	if err := writer.store.Save(model.AllocationStatus{
		ID:              "mid-alloc-1",
		Pool:            model.PoolFull,
		SelectedBackend: model.BackendARC,
		State:           model.StateReserved,
		ExpiresAt:       time.Now().Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("seed reserved: %v", err)
	}

	cleanupSeen = false
	restartedBackend := &testCleanupBackend{
		testBackend: testBackend{name: model.BackendARC},
		cleanupSeen: &cleanupSeen,
	}
	restartObserver := &recordingRestartObserver{}
	restarted := NewService(cfg, backend.NewRegistry(restartedBackend), nil)
	// Construction already ran reconcile; attach observer and assert store outcome.
	restarted.SetObserver(restartObserver)

	status, ok := restarted.Get("mid-alloc-1")
	if !ok {
		t.Fatal("expected mid-allocate record to remain visible")
	}
	if status.State != model.StateQuarantined {
		t.Fatalf("expected quarantined mid-allocate record, got %s (%q)", status.State, status.Error)
	}
	if !strings.Contains(status.Error, "mid-allocate") && !strings.Contains(status.Error, "restart reconcile") {
		t.Fatalf("expected restart reconcile reason, got %q", status.Error)
	}
	if status.RunnerLabel == "" {
		t.Fatal("expected reconstructed runner label for cleanup")
	}
	if !cleanupSeen {
		t.Fatal("expected CleanupBackend.Cleanup for reconstructed mid-allocate runner")
	}
	// Slot freed: new allocate should succeed against maxRunners=1.
	if _, err := restarted.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute}); err != nil {
		t.Fatalf("expected capacity released after mid-allocate quarantine, got %v", err)
	}
}

func TestMemoryStoreRestartCapacityGapCreatesHolds(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: store.TypeMemory}
	cfg.Broker.DefaultJobTimeout = 15 * time.Minute
	// Enable codebuild on lite with capacity reporter claiming 2 active runners
	// while the local memory store is empty after "restart".
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[i].Backends {
			backendCfg.Enabled = name == model.BackendCodeBuild
			backendCfg.Healthy = true
			if name == model.BackendCodeBuild {
				backendCfg.MaxRunners = 3
			}
			cfg.Pools[i].Backends[name] = backendCfg
		}
	}

	capBackend := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status: backend.CapacityStatus{
			MaxRunners:    3,
			ActiveRunners: 2,
		},
	}
	// Construction runs restart reconciliation against the capacity backend.
	service := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, capBackend), nil)

	holds := 0
	for _, status := range service.store.List() {
		if status.Metadata[restartOrphanHoldMetadataKey] == restartOrphanHoldMetadataVal {
			holds++
			if status.State != model.StateReserved {
				t.Fatalf("expected reserved hold, got %s", status.State)
			}
			if status.SelectedBackend != model.BackendCodeBuild {
				t.Fatalf("unexpected hold backend %s", status.SelectedBackend)
			}
		}
	}
	if holds != 2 {
		t.Fatalf("expected 2 restart orphan holds, got %d", holds)
	}

	// Only one free local slot remains (max 3, 2 holds) so a third allocate works
	// and a fourth must fail.
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite, JobTimeout: time.Minute}); err != nil {
		t.Fatalf("expected one free slot after holds, got %v", err)
	}
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite, JobTimeout: time.Minute}); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected no capacity after holds absorb orphans, got %v", err)
	}

	// Metrics fire when reconcile runs with an observer attached. Drop holds so
	// the capacity gap is visible again, then re-run.
	observer := &recordingRestartObserver{}
	service.SetObserver(observer)
	for _, status := range service.store.List() {
		if status.Metadata[restartOrphanHoldMetadataKey] != restartOrphanHoldMetadataVal {
			continue
		}
		if pool, err := service.resolvePool(status.Pool); err == nil {
			service.release(context.Background(), pool, status.SelectedBackend, status)
		}
		_ = service.store.Delete(status.ID)
	}
	// Also drop the live allocation so local accounted is 0.
	for _, status := range service.store.List() {
		if status.State == model.StateReady {
			if pool, err := service.resolvePool(status.Pool); err == nil {
				service.release(context.Background(), pool, status.SelectedBackend, status)
			}
			_ = service.store.Delete(status.ID)
		}
	}
	if err := service.reconcileRestartOrphans(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var gapCount int
	for _, call := range observer.orphanCalls {
		if call.reason == orphanReasonCapacityGap && call.backend == model.BackendCodeBuild {
			gapCount += call.count
		}
	}
	if gapCount != 2 {
		t.Fatalf("expected capacity_gap orphan count 2, got %d calls=%#v", gapCount, observer.orphanCalls)
	}
}

func TestFileStoreRehydrateExpiresUnrehydratableAllocation(t *testing.T) {
	statePath := t.TempDir() + "/allocations.json"
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: statePath}

	writer := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, testBackend{name: model.BackendCodeBuild}), nil)
	if err := writer.store.Save(model.AllocationStatus{
		ID:              "stale-codebuild",
		Pool:            model.PoolLite,
		SelectedBackend: model.BackendCodeBuild,
		ExpiresAt:       time.Now().Add(30 * time.Minute),
		State:           model.StateReady,
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	restarted := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, testBackend{name: model.BackendCodeBuild}), nil)
	if err := restarted.Health(context.Background()); err != nil {
		t.Fatalf("restarted service health should ignore unrehydratable state: %v", err)
	}
	status, ok := restarted.Get("stale-codebuild")
	if !ok {
		t.Fatal("expected stale allocation to remain visible")
	}
	if status.State != model.StateExpired {
		t.Fatalf("expected stale allocation to be expired, got %s", status.State)
	}
	if !strings.Contains(status.Error, "rehydrate skipped") {
		t.Fatalf("expected rehydrate skip reason, got %q", status.Error)
	}
}

func TestFileStoreRehydrateExpiresPastDeadlineAllocation(t *testing.T) {
	statePath := t.TempDir() + "/allocations.json"
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: statePath}

	writer := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	if err := writer.store.Save(model.AllocationStatus{
		ID:              "expired-active",
		Pool:            model.PoolFull,
		SelectedBackend: model.BackendARC,
		ExpiresAt:       time.Now().Add(-time.Minute),
		State:           model.StateReady,
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	restarted := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	if err := restarted.Health(context.Background()); err != nil {
		t.Fatalf("restarted service health should ignore expired active state: %v", err)
	}
	status, ok := restarted.Get("expired-active")
	if !ok {
		t.Fatal("expected expired allocation to remain visible")
	}
	if status.State != model.StateExpired {
		t.Fatalf("expected allocation to be expired, got %s", status.State)
	}
}

func TestNoCapacityFailsFastInsteadOfEnteringQueue(t *testing.T) {
	now := time.Unix(2000, 0)
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.Queue.Enabled = true
		cfg.Broker.Queue.RetryAfter = time.Second
		cfg.Broker.Queue.MaxAttempts = 2
		cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
			Enabled:    true,
			Healthy:    true,
			MaxRunners: 1,
			Template:   "arc-full",
		}
	})
	service.now = func() time.Time { return now }

	_, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if err != nil {
		t.Fatalf("first allocate: %v", err)
	}
	_, err = service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected no-capacity error, got %v", err)
	}
	if queueableError(err) {
		t.Fatalf("no-capacity exhaustion must fail fast instead of entering the admission queue")
	}
	for _, status := range service.store.List() {
		if status.State == model.StatePending {
			t.Fatalf("no-capacity exhaustion should fail fast, got pending allocation %+v", status)
		}
	}
}

func TestQueueRetriesTransientBackendFailure(t *testing.T) {
	now := time.Unix(3000, 0)
	cfg := config.Default()
	cfg.Broker.Queue.Enabled = true
	cfg.Broker.Queue.RetryAfter = time.Second
	cfg.Broker.Queue.MaxAttempts = 2
	cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
		Enabled:    true,
		Healthy:    true,
		MaxRunners: 1,
		Template:   "arc-full",
	}
	backendImpl := &sequenceBackend{
		testBackend: testBackend{name: model.BackendARC},
		errs:        []error{backend.NewClassifiedError(backend.FailureReasonTransport, errors.New("temporary transport failure"))},
	}
	service := NewService(cfg, backend.NewRegistry(backendImpl), nil)
	service.now = func() time.Time { return now }

	pending, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: time.Minute})
	if err != nil {
		t.Fatalf("expected transient failure to queue, got %v", err)
	}
	if pending.State != model.StatePending {
		t.Fatalf("expected pending allocation, got %+v", pending)
	}

	now = now.Add(2 * time.Second)
	if updated := service.ReconcileQueue(context.Background(), now); updated != 1 {
		t.Fatalf("expected one queue retry, got %d", updated)
	}
	retried, ok := service.Get(pending.ID)
	if !ok {
		t.Fatal("expected allocation to remain addressable")
	}
	if retried.State != model.StateReady {
		t.Fatalf("expected retry to become ready, got %+v", retried)
	}
	if retried.RunnerLabel == "" {
		t.Fatalf("expected ready allocation to include runner label: %+v", retried)
	}
}

func TestAllocatePrefersARCOverWeightedCloudBackends(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.Scheduler = scheduler.NameWeightedRoundRobin

		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Weight = 3
		codebuildCfg.MaxRunners = 1
		pool.Backends[model.BackendCodeBuild] = codebuildCfg

		arcCfg := pool.Backends[model.BackendARC]
		arcCfg.Weight = 1
		arcCfg.MaxRunners = 1
		pool.Backends[model.BackendARC] = arcCfg
	})

	for index := range 4 {
		allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
		if err != nil {
			t.Fatalf("allocate #%d failed: %v", index+1, err)
		}
		if allocation.SelectedBackend != model.BackendARC {
			t.Fatalf("allocate #%d selected %s, want ARC", index+1, allocation.SelectedBackend)
		}
		if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
			t.Fatalf("cancel #%d failed", index+1)
		}
	}
}

func TestAllocateARCFirstFallbackOnSaturation(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.ARCFirst.SaturationWait = 0
	cfg.Broker.ARCFirst.PollInterval = 0
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		arcCfg := cfg.Pools[index].Backends[model.BackendARC]
		arcCfg.MaxRunners = 1
		cfg.Pools[index].Backends[model.BackendARC] = arcCfg
		cloudCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		cloudCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendCodeBuild] = cloudCfg
	}
	service := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, testBackend{name: model.BackendCodeBuild}), nil)
	if _, err := service.reserveForBackend(cfg.Pools[1], model.BackendARC); err != nil {
		t.Fatalf("occupy ARC capacity: %v", err)
	}
	var output strings.Builder
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	started := time.Now()
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("allocate with saturated ARC: %v", err)
	}
	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("selected %s, want codebuild fallback", allocation.SelectedBackend)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("fallback took %s with saturationWait=0, want immediate fallback", elapsed)
	}
	if !strings.Contains(output.String(), "event=arc_fallback") || !strings.Contains(output.String(), "fallback_reason=saturated") {
		t.Fatalf("missing saturation fallback reason in logs: %s", output.String())
	}
}

func TestFallbackBackendsIncludesConfiguredNonCloudBackends(t *testing.T) {
	pool := model.PoolConfig{Backends: map[model.BackendName]model.BackendConfig{
		model.BackendARC:            {Enabled: true},
		model.BackendCodeBuild:      {Enabled: true},
		model.BackendName("custom"): {Enabled: true},
	}}
	got := fallbackBackends(pool).Backends
	if _, ok := got[model.BackendARC]; ok {
		t.Fatal("fallback set should exclude ARC")
	}
	for _, name := range []model.BackendName{model.BackendCodeBuild, model.BackendName("custom")} {
		if _, ok := got[name]; !ok {
			t.Errorf("fallback set omitted configured backend %q", name)
		}
	}
}

func TestAllocateARCFirstFallbackWhenARCDown(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.ARCFirst.SaturationWait = 0
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		arcCfg := cfg.Pools[index].Backends[model.BackendARC]
		arcCfg.Healthy = false
		cfg.Pools[index].Backends[model.BackendARC] = arcCfg
		cloudCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		cloudCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendCodeBuild] = cloudCfg
	}
	service := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, testBackend{name: model.BackendCodeBuild}), nil)
	var output strings.Builder
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("allocate with unhealthy ARC: %v", err)
	}
	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("selected %s, want codebuild fallback", allocation.SelectedBackend)
	}
	if !strings.Contains(output.String(), "event=arc_fallback") || !strings.Contains(output.String(), "fallback_reason=unhealthy") {
		t.Fatalf("missing unhealthy fallback reason in logs: %s", output.String())
	}
	if !strings.Contains(output.String(), "fallback_to=cloud") {
		t.Fatalf("want fallback_to=cloud for a cloud fallback: %s", output.String())
	}
}

func TestFallbackTargetReportsLocalWhenNoCloudBackend(t *testing.T) {
	local := model.PoolConfig{Backends: map[model.BackendName]model.BackendConfig{
		model.BackendName("kubernetes-desktop"): {Enabled: true, Healthy: true, MaxRunners: 4},
		model.BackendLambda:                     {Enabled: false, Healthy: true, MaxRunners: 2},
	}}
	if got := fallbackTarget(local); got != "local" {
		t.Fatalf("fallbackTarget = %q, want local", got)
	}
	cloud := model.PoolConfig{Backends: map[model.BackendName]model.BackendConfig{
		model.BackendCodeBuild: {Enabled: true, Healthy: true, MaxRunners: 1},
	}}
	if got := fallbackTarget(cloud); got != "cloud" {
		t.Fatalf("fallbackTarget = %q, want cloud", got)
	}
}

func TestAllocateSkipsTierExceededBackend(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
		for index := range cfg.Pools {
			if cfg.Pools[index].Name != model.PoolLite {
				continue
			}
			codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
			codebuildCfg.Enabled = true
			codebuildCfg.MaxRunners = 1
			cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg
		}
	})
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendARC, State: tier.StateExceeded, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendCodeBuild, State: tier.StateHealthy, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	service.SetTierManager(manager)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild after tier filtering, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateUsesDeprioritizedBackendOnlyAfterHealthyBackends(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
		for index := range cfg.Pools {
			if cfg.Pools[index].Name != model.PoolLite {
				continue
			}
			codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
			codebuildCfg.Enabled = true
			codebuildCfg.MaxRunners = 1
			cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg

			arcCfg := cfg.Pools[index].Backends[model.BackendARC]
			arcCfg.MaxRunners = 1
			cfg.Pools[index].Backends[model.BackendARC] = arcCfg
		}
	})
	manager := tier.NewManager()
	now := time.Now()
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendARC, State: tier.StateApproaching, Action: tier.ActionDeprioritize, UpdatedAt: now})
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendCodeBuild, State: tier.StateHealthy, Action: tier.ActionDisable, UpdatedAt: now})
	service.SetTierManager(manager)

	first, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("first allocate failed: %v", err)
	}
	if first.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected healthy codebuild before deprioritized arc, got %s", first.SelectedBackend)
	}

	second, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("second allocate failed: %v", err)
	}
	if second.SelectedBackend != model.BackendARC {
		t.Fatalf("expected deprioritized arc after healthy capacity is full, got %s", second.SelectedBackend)
	}
}

func TestAllocateRejectsPinnedTierBlockedBackend(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
	})
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendARC, State: tier.StateExceeded, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	service.SetTierManager(manager)

	pinned := model.BackendARC
	_, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite, Backend: &pinned})
	if !errors.Is(err, ErrBackendTierBlocked) {
		t.Fatalf("expected tier blocked error, got %v", err)
	}
}

func TestPinnedHealthyTierBackendStillReturnsCapacityErrorWhenFull(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
		for index := range cfg.Pools {
			if cfg.Pools[index].Name != model.PoolLite {
				continue
			}
			arcCfg := cfg.Pools[index].Backends[model.BackendARC]
			arcCfg.MaxRunners = 1
			cfg.Pools[index].Backends[model.BackendARC] = arcCfg
		}
	})
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendARC, State: tier.StateHealthy, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	service.SetTierManager(manager)

	pinned := model.BackendARC
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite, Backend: &pinned}); err != nil {
		t.Fatalf("first pinned allocation failed: %v", err)
	}
	_, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite, Backend: &pinned})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected capacity error for full pinned backend, got %v", err)
	}
}

func TestAllocatePassesThroughUnknownTierStateByDefault(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
	})
	service.SetTierManager(tier.NewManager())

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend == "" {
		t.Fatal("expected allocation to pass through unknown tier state")
	}
}

func TestAllocateBlocksWhenAllBackendsExceededUnderPassThrough(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
		cfg.Broker.TierRouting.FailureMode = tier.FailureModePassThrough
		cfg.Broker.Queue.Enabled = false
	})
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{
		Pool:      model.PoolLite,
		Backend:   model.BackendARC,
		State:     tier.StateExceeded,
		Action:    tier.ActionDisable,
		UpdatedAt: time.Now(),
	})
	service.SetTierManager(manager)

	_, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err == nil {
		t.Fatal("expected allocation to be blocked when backend is explicitly exceeded with ActionDisable")
	}
	if !errors.Is(err, ErrBackendTierBlocked) {
		t.Fatalf("expected ErrBackendTierBlocked, got: %v", err)
	}
}

func TestAllocateUsesTierFallbackBackends(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.TierRouting.Enabled = true
		cfg.Broker.TierRouting.FailureMode = tier.FailureModeFallback
		cfg.Broker.TierRouting.FallbackBackends = []model.BackendName{model.BackendARC}
		for index := range cfg.Pools {
			if cfg.Pools[index].Name != model.PoolLite {
				continue
			}
			codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
			codebuildCfg.Enabled = true
			codebuildCfg.MaxRunners = 1
			cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg
		}
	})
	manager := tier.NewManager()
	for _, backendName := range []model.BackendName{model.BackendARC, model.BackendCodeBuild} {
		manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: backendName, State: tier.StateExceeded, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	}
	service.SetTierManager(manager)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected arc fallback, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateUsesPriorityFairShareScheduler(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.FairShare.Enabled = true

		arcCfg := pool.Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 4
		pool.Backends[model.BackendARC] = arcCfg

		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 4
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})

	pinnedArc := model.BackendARC
	for range 2 {
		_, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:          model.PoolLite,
			Backend:       &pinnedArc,
			Tenant:        "tenant-a",
			PriorityClass: string(model.PriorityClassHigh),
			JobTimeout:    5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("tenant-a arc allocation failed: %v", err)
		}
	}

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:          model.PoolLite,
		Tenant:        "tenant-b",
		PriorityClass: string(model.PriorityClassNormal),
		JobTimeout:    5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("tenant-b normal allocation failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected ARC to remain first under fair-share, got %s", allocation.SelectedBackend)
	}
	if allocation.Tenant != "tenant-b" {
		t.Fatalf("expected tenant metadata on allocation, got %q", allocation.Tenant)
	}
	if allocation.PriorityClass != string(model.PriorityClassNormal) {
		t.Fatalf("expected priority metadata on allocation, got %q", allocation.PriorityClass)
	}

	if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
		t.Fatal("expected cancel to succeed")
	}
}

func TestARCFirstOverridesFairShareWeightedRoundRobin(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.Scheduler = scheduler.NameWeightedRoundRobin
		pool.FairShare.Enabled = true
		// Keep only arc + codebuild so the weight ring is deterministic.
		pool.Backends = map[model.BackendName]model.BackendConfig{
			model.BackendARC: {
				Enabled: true, Healthy: true, MaxRunners: 10, Weight: 1,
				Capabilities: []string{"cluster-local"},
			},
			model.BackendCodeBuild: {
				Enabled: true, Healthy: true, MaxRunners: 10, Weight: 3,
				Capabilities: []string{"docker"},
			},
		}
	})

	for index := range 4 {
		allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			Tenant:     "tenant-a",
			JobTimeout: 5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("allocate #%d failed: %v", index+1, err)
		}
		if allocation.SelectedBackend != model.BackendARC {
			t.Fatalf("allocate #%d selected %s, want ARC (ARC-first overrides scheduler rotation)", index+1, allocation.SelectedBackend)
		}
		if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
			t.Fatalf("cancel #%d failed", index+1)
		}
	}
}

func TestAllocateFailsForUnknownScheduler(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name == model.PoolLite {
			pool.Scheduler = "not-a-real-scheduler"
		}
	})

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite}); err == nil {
		t.Fatal("expected invalid scheduler configuration to fail")
	}

	if err := service.Health(context.Background()); err == nil {
		t.Fatal("expected health check to fail for invalid scheduler configuration")
	}
}

func TestAllocateReturnsRunnerLabel(t *testing.T) {
	service := newService()

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected ARC backend, got %s", allocation.SelectedBackend)
	}

	if allocation.RunnerLabel == "" {
		t.Fatal("expected non-empty runner label")
	}
}

func TestAllocateRespectsPinnedBackendTimeoutLimit(t *testing.T) {
	service := newService()
	backend := model.BackendCodeBuild

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backend,
		JobTimeout: 30 * time.Minute,
	}); err == nil {
		t.Fatal("expected timeout limit validation to fail")
	}
}

func TestAllocateSkipsBackendsThatCannotSatisfyTimeout(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, cfg := range pool.Backends {
			cfg.Enabled = false
			pool.Backends[name] = cfg
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 1
		lambdaCfg.MaxJobDuration = 15 * time.Minute
		pool.Backends[model.BackendLambda] = lambdaCfg
	})

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 20 * time.Minute,
	}); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected timeout-ineligible backend to be skipped as no capacity, got %v", err)
	}

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected later valid allocation to use available lambda capacity: %v", err)
	}
	if allocation.SelectedBackend != model.BackendLambda {
		t.Fatalf("expected lambda backend, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateOpensCircuitForClassifiedBackendFailureAndFallsBack(t *testing.T) {
	cfg := config.Default()
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[index].Backends {
			backendCfg.Enabled = false
			cfg.Pools[index].Backends[name] = backendCfg
		}
		codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.CircuitBreaker.Enabled = true
		codebuildCfg.CircuitBreaker.FailureThreshold = 1
		cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg

		lambdaCfg := cfg.Pools[index].Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 1
		cfg.Pools[index].Backends[model.BackendLambda] = lambdaCfg
	}

	service := NewService(
		cfg,
		backend.NewRegistry(
			failingBackend{
				testBackend: testBackend{name: model.BackendCodeBuild},
				err:         backend.NewClassifiedError(backend.FailureReasonTimeout, context.DeadlineExceeded),
			},
			testBackend{name: model.BackendLambda},
		),
		nil,
	)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	pinned := model.BackendCodeBuild
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected classified timeout failure, got %v", err)
	}

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected fallback allocation to succeed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendLambda {
		t.Fatalf("expected circuit-open codebuild to be skipped in favor of lambda, got %s", allocation.SelectedBackend)
	}

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	}); !errors.Is(err, ErrBackendCircuitOpen) {
		t.Fatalf("expected pinned open backend to fail fast, got %v", err)
	}
}

func TestCompleteFailureClassOpensCircuit(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.CircuitBreaker.Enabled = true
		codebuildCfg.CircuitBreaker.FailureThreshold = 1
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
	pinned := model.BackendCodeBuild
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	_, ok, err := service.Complete(context.Background(), allocation.ID, completionRequest{
		State:        "failed",
		Error:        "runner timed out waiting for job",
		FailureClass: backend.FailureReasonWaitTimeout,
	})
	if err != nil || !ok {
		t.Fatalf("completion failed: ok=%v err=%v", ok, err)
	}

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	}); !errors.Is(err, ErrBackendCircuitOpen) {
		t.Fatalf("expected pinned open backend to fail fast, got %v", err)
	}
}

func TestRateLimitedPinnedBackendFallsBackToAnotherBackend(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.RateLimit.Enabled = true
		codebuildCfg.RateLimit.Permits = 1
		codebuildCfg.RateLimit.Interval = time.Minute
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 1
		pool.Backends[model.BackendLambda] = lambdaCfg
	})
	service.now = func() time.Time { return time.Unix(1000, 0) }

	pinned := model.BackendCodeBuild
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}
	if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
		t.Fatal("cancel failed")
	}

	fallback, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected second allocation to fall back from rate-limited pinned backend: %v", err)
	}
	if fallback.SelectedBackend != model.BackendLambda {
		t.Fatalf("expected fallback backend %s, got %s", model.BackendLambda, fallback.SelectedBackend)
	}
}

func TestRateLimitedPinnedBackendFailsFastWhenNoFallbackBackendAvailable(t *testing.T) {
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		cfg.Broker.Queue.Enabled = true
		for index := range cfg.Pools {
			pool := &cfg.Pools[index]
			if pool.Name != model.PoolLite {
				continue
			}
			for name, backendCfg := range pool.Backends {
				backendCfg.Enabled = false
				pool.Backends[name] = backendCfg
			}
			codebuildCfg := pool.Backends[model.BackendCodeBuild]
			codebuildCfg.Enabled = true
			codebuildCfg.Healthy = true
			codebuildCfg.MaxRunners = 1
			codebuildCfg.RateLimit.Enabled = true
			codebuildCfg.RateLimit.Permits = 1
			codebuildCfg.RateLimit.Interval = time.Minute
			pool.Backends[model.BackendCodeBuild] = codebuildCfg
		}
	})
	service.now = func() time.Time { return time.Unix(1000, 0) }

	pinned := model.BackendCodeBuild
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}
	if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
		t.Fatal("cancel failed")
	}

	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if !errors.Is(err, ErrBackendRateLimited) {
		t.Fatalf("expected rate limit error, got %v", err)
	}
	if !strings.Contains(err.Error(), "no fallback backend is available") {
		t.Fatalf("expected explicit fallback exhaustion message, got %v", err)
	}
	for _, status := range service.store.List() {
		if status.State == model.StatePending {
			t.Fatalf("rate-limited fallback exhaustion should fail fast, got pending allocation %+v", status)
		}
	}
}

func TestRateLimitedErrorsAreNotQueued(t *testing.T) {
	err := fmt.Errorf("pinned backend %q is rate-limited and no fallback backend is available: %w", model.BackendLambda, ErrBackendRateLimited)
	if queueableError(err) {
		t.Fatalf("rate-limited fallback exhaustion must fail fast instead of entering the admission queue")
	}
}

func TestHalfOpenAdmissionDoesNotConsumeProbeSlotDuringFiltering(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.CircuitBreaker.Enabled = true
		codebuildCfg.CircuitBreaker.FailureThreshold = 1
		codebuildCfg.CircuitBreaker.OpenDuration = time.Minute
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }
	pinned := model.BackendCodeBuild

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("initial allocation failed: %v", err)
	}
	_, _, err = service.Complete(context.Background(), allocation.ID, completionRequest{
		State:        "failed",
		FailureClass: backend.FailureReasonWaitTimeout,
	})
	if err != nil {
		t.Fatalf("completion failed: %v", err)
	}

	now = now.Add(2 * time.Minute)
	recovered, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected half-open allocation to be admitted, got %v", err)
	}
	if recovered.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild, got %s", recovered.SelectedBackend)
	}
}

func TestProbeRecoveryRequiresConsecutiveSuccesses(t *testing.T) {
	probe := &probeBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		errs: []error{
			nil,
			backend.NewClassifiedError(backend.FailureReasonProbeFailed, context.DeadlineExceeded),
			nil,
			nil,
		},
	}
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.CircuitBreaker.Enabled = true
		codebuildCfg.CircuitBreaker.FailureThreshold = 1
		codebuildCfg.CircuitBreaker.OpenDuration = time.Second
		codebuildCfg.CircuitBreaker.ProbeInterval = time.Second
		codebuildCfg.CircuitBreaker.RecoverySuccessThreshold = 2
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
	service.registry = backend.NewRegistry(probe)
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }
	pinned := model.BackendCodeBuild

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("initial allocation failed: %v", err)
	}
	_, _, err = service.Complete(context.Background(), allocation.ID, completionRequest{
		State:        "failed",
		FailureClass: backend.FailureReasonWaitTimeout,
	})
	if err != nil {
		t.Fatalf("completion failed: %v", err)
	}

	for i := 0; i < 3; i++ {
		now = now.Add(2 * time.Second)
		service.ReconcileBackendHealth()
		if _, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			Backend:    &pinned,
			JobTimeout: 5 * time.Minute,
		}); !errors.Is(err, ErrBackendCircuitOpen) {
			t.Fatalf("expected circuit to remain open after probe step %d, got %v", i+1, err)
		}
	}

	now = now.Add(2 * time.Second)
	service.ReconcileBackendHealth()
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("expected circuit to close after consecutive probe successes, got %v", err)
	}
}

func TestAllocateRejectsPinnedLambdaWhenLambdaBackendIsDisabled(t *testing.T) {
	service := newService()
	backend := model.BackendLambda

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backend,
		JobTimeout: 5 * time.Minute,
	})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected disabled pinned lambda to fail capacity check, got %v", err)
	}
}

func TestAllocateUsesLambdaWhenLambdaBackendIsEnabled(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.MaxRunners = 1
		pool.Backends[model.BackendLambda] = lambdaCfg
	})
	backend := model.BackendLambda

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backend,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected lambda pin to select lambda when enabled: %v", err)
	}
	if allocation.SelectedBackend != model.BackendLambda {
		t.Fatalf("expected lambda backend, got %s", allocation.SelectedBackend)
	}
}

func TestReconcileWarmPoolsCreatesWarmAllocation(t *testing.T) {
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)

	service.ReconcileWarmPools()

	statuses := service.store.List()
	if len(statuses) != 1 {
		t.Fatalf("expected one warm allocation, got %d", len(statuses))
	}
	warm := statuses[0]
	if warm.State != model.StateWarm {
		t.Fatalf("expected warm state, got %s", warm.State)
	}
	if got := warm.Metadata[backend.MetadataLaunchModeKey]; got != launchModeWarm {
		t.Fatalf("expected launch mode %q, got %q", launchModeWarm, got)
	}
	if counting.provisionCount != 1 {
		t.Fatalf("expected one warm provisioning call, got %d", counting.provisionCount)
	}
}

func TestReconcileWarmPoolsSkipsTierBlockedBackend(t *testing.T) {
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.cfg.Broker.TierRouting.Enabled = true
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{Pool: model.PoolLite, Backend: model.BackendEC2, State: tier.StateExceeded, Action: tier.ActionDisable, UpdatedAt: time.Now()})
	service.SetTierManager(manager)

	service.ReconcileWarmPools()

	if counting.provisionCount != 0 {
		t.Fatalf("expected tier-blocked backend not to prewarm, got %d provisions", counting.provisionCount)
	}
	if statuses := service.store.List(); len(statuses) != 0 {
		t.Fatalf("expected no warm allocations, got %+v", statuses)
	}
}

func TestAllocatePrefersWarmAllocationOverColdLaunch(t *testing.T) {
	now := time.Unix(1000, 0)
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.now = func() time.Time { return now }

	service.ReconcileWarmPools()

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocation failed: %v", err)
	}
	if allocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
		t.Fatalf("expected warm launch mode, got %q", allocation.Metadata[backend.MetadataLaunchModeKey])
	}
	statuses := service.store.List()
	if len(statuses) != 1 {
		t.Fatalf("expected only consumed warm allocation to remain stored, got %+v", statuses)
	}
	if statuses[0].ID != allocation.ID || statuses[0].State != model.StateReady {
		t.Fatalf("expected stored allocation to be consumed warm allocation, got %+v", statuses[0])
	}

	secondAllocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("follow-up allocation failed: %v", err)
	}
	if secondAllocation.Metadata[backend.MetadataLaunchModeKey] != launchModeCold {
		t.Fatalf("expected fallback cold launch mode, got %q", secondAllocation.Metadata[backend.MetadataLaunchModeKey])
	}
	if counting.provisionCount != 2 {
		t.Fatalf("expected one warm then one cold provision call, got %d", counting.provisionCount)
	}

	var warmCount int
	for _, status := range service.store.List() {
		if status.State == model.StateWarm {
			warmCount++
		}
	}
	if warmCount != 0 {
		t.Fatalf("expected warm allocation to be consumed, got %d", warmCount)
	}

	if _, ok := service.Get(secondAllocation.ID); !ok {
		t.Fatal("expected second allocation to be stored")
	}
}

func TestConcurrentAllocateDoesNotDoubleConsumeWarm(t *testing.T) {
	now := time.Unix(1000, 0)
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		// Warm prewarm holds 1 slot; concurrent workers each cold-reserve before
		// warm claim, so MaxRunners must be >= 1(warm) + workers.
		codebuildCfg.MaxRunners = 4
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.now = func() time.Time { return now }

	service.ReconcileWarmPools()
	warmBefore := filterWarmAllocations(service.store.List(), model.PoolLite, model.BackendEC2)
	if len(warmBefore) != 1 {
		t.Fatalf("expected one warm allocation before concurrent allocate, got %d", len(warmBefore))
	}
	warmID := warmBefore[0].ID

	const workers = 2
	start := make(chan struct{})
	type result struct {
		status model.AllocationStatus
		err    error
	}
	results := make([]result, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			status, err := service.Allocate(context.Background(), model.AllocationRequest{
				Pool:       model.PoolLite,
				JobTimeout: 5 * time.Minute,
				// Distinct tenants so fair-share / correlation paths stay independent.
				Tenant: fmt.Sprintf("tenant-%d", i),
			})
			results[i] = result{status: status, err: err}
		}()
	}
	close(start)
	wg.Wait()

	ids := make(map[string]struct{}, workers)
	labels := make(map[string]struct{}, workers)
	var warmHits int
	for i, res := range results {
		if res.err != nil {
			t.Fatalf("worker %d allocate failed: %v", i, res.err)
		}
		if res.status.ID == "" {
			t.Fatalf("worker %d returned empty allocation id", i)
		}
		if _, dup := ids[res.status.ID]; dup {
			t.Fatalf("duplicate allocation id %q handed to two jobs", res.status.ID)
		}
		ids[res.status.ID] = struct{}{}
		if res.status.RunnerLabel != "" {
			if _, dup := labels[res.status.RunnerLabel]; dup {
				t.Fatalf("duplicate runner label %q handed to two jobs", res.status.RunnerLabel)
			}
			labels[res.status.RunnerLabel] = struct{}{}
		}
		if res.status.Metadata[backend.MetadataLaunchModeKey] == launchModeWarm {
			warmHits++
			if res.status.ID != warmID {
				t.Fatalf("warm launch used unexpected id %q, want %q", res.status.ID, warmID)
			}
		}
	}
	if warmHits != 1 {
		t.Fatalf("expected exactly one warm consumption, got %d (results=%+v)", warmHits, results)
	}
	if len(ids) != workers {
		t.Fatalf("expected %d unique allocation ids, got %d", workers, len(ids))
	}

	// The pre-warmed runner must not still be StateWarm after exclusive claim.
	if remaining := filterWarmAllocations(service.store.List(), model.PoolLite, model.BackendEC2); len(remaining) != 0 {
		t.Fatalf("expected no residual warm allocations, got %+v", remaining)
	}
}

func TestAllocateWarmHitDoesNotLeakFairShareCapacity(t *testing.T) {
	// Regression for #61: consuming a warm allocation must release the discarded
	// cold reservation via the fair-share-aware path, and re-attribute warm
	// capacity from the prewarm "default" tenant to the consumer so cancel
	// correctly frees capacity.
	now := time.Unix(1000, 0)
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.FairShare.Enabled = true
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.now = func() time.Time { return now }

	service.ReconcileWarmPools()
	if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 1 {
		t.Fatalf("expected fair-share active=1 after warm prewarm, got %d", active)
	}

	// Repeated warm hits must not permanently inflate fair-share active.
	// MaxRunners=2: warm holds 1; after consume still 1; cancel frees it.
	for i := 0; i < 3; i++ {
		allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			Tenant:     "tenant-a",
			JobTimeout: 5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("warm allocate #%d failed: %v", i+1, err)
		}
		if allocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
			t.Fatalf("allocate #%d: expected warm launch mode, got %q", i+1, allocation.Metadata[backend.MetadataLaunchModeKey])
		}
		if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 1 {
			t.Fatalf("after warm hit #%d: expected fair-share active=1 (no cold leak), got %d", i+1, active)
		}
		if _, ok := service.Cancel(context.Background(), allocation.ID); !ok {
			t.Fatalf("cancel #%d failed", i+1)
		}
		if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 0 {
			t.Fatalf("after cancel #%d: expected fair-share active=0, got %d", i+1, active)
		}
		service.ReconcileWarmPools()
		if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 1 {
			t.Fatalf("after re-warm #%d: expected fair-share active=1, got %d", i+1, active)
		}
	}

	// Drain warm, fill to MaxRunners with cold allocations, and assert capacity
	// is still enforced (proves earlier warm hits did not leave active elevated).
	for _, status := range service.store.List() {
		if status.State == model.StateWarm || status.State == model.StateReady {
			service.Cancel(context.Background(), status.ID)
		}
	}
	a1, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, Tenant: "tenant-a", JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("capacity probe allocate 1 failed: %v", err)
	}
	a2, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, Tenant: "tenant-b", JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("capacity probe allocate 2 failed: %v", err)
	}
	if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 2 {
		t.Fatalf("expected fair-share active=2 at capacity, got %d", active)
	}
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, Tenant: "tenant-c", JobTimeout: 5 * time.Minute,
	}); !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected ErrNoCapacity at max runners, got %v", err)
	}
	service.Cancel(context.Background(), a1.ID)
	service.Cancel(context.Background(), a2.ID)
	if active := service.fairShare.Active(model.PoolLite, model.BackendEC2); active != 0 {
		t.Fatalf("expected fair-share active=0 after draining, got %d", active)
	}
}

func TestFileStoreWarmConsumptionRehydratesOnlyRealAllocation(t *testing.T) {
	statePath := t.TempDir() + "/allocations.json"
	now := time.Unix(1000, 0)
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "file", Path: statePath}
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[index].Backends {
			backendCfg.Enabled = false
			cfg.Pools[index].Backends[name] = backendCfg
		}
		codebuildCfg := cfg.Pools[index].Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		cfg.Pools[index].Backends[model.BackendEC2] = codebuildCfg
	}

	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	first := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, counting), nil)
	first.now = func() time.Time { return now }
	first.ReconcileWarmPools()

	warmAllocation, err := first.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("warm allocation failed: %v", err)
	}
	if warmAllocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
		t.Fatalf("expected warm launch mode, got %q", warmAllocation.Metadata[backend.MetadataLaunchModeKey])
	}

	restarted := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, counting), nil)
	restarted.now = func() time.Time { return now }
	coldAllocation, err := restarted.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("expected one remaining capacity slot after restart, got %v", err)
	}
	if coldAllocation.Metadata[backend.MetadataLaunchModeKey] != launchModeCold {
		t.Fatalf("expected cold launch after warm was consumed, got %q", coldAllocation.Metadata[backend.MetadataLaunchModeKey])
	}
}

func TestReconcileWarmPoolsRecyclesExpiredWarmAllocation(t *testing.T) {
	now := time.Unix(1000, 0)
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		codebuildCfg.WarmTTL = time.Minute
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.now = func() time.Time { return now }

	service.ReconcileWarmPools()
	if counting.provisionCount != 1 {
		t.Fatalf("expected one warm provisioning call, got %d", counting.provisionCount)
	}

	now = now.Add(2 * time.Minute)
	service.ReconcileWarmPools()

	warmCount := 0
	for _, status := range service.store.List() {
		if status.State == model.StateWarm {
			warmCount++
		}
	}
	if warmCount != 1 {
		t.Fatalf("expected one active warm allocation after recycle/recreate, got %d", warmCount)
	}
	if counting.provisionCount != 2 {
		t.Fatalf("expected expired warm to be recreated, provision call count=%d", counting.provisionCount)
	}
	failedCount := 0
	for _, status := range service.store.List() {
		if status.State == model.StateFailed {
			failedCount++
		}
	}
	if failedCount == 0 {
		t.Fatalf("expected at least one failed allocation from recycled warm allocation")
	}
	if _, ok := service.Get(service.store.List()[0].ID); !ok {
		t.Fatal("expected active warm allocation to be stored")
	}
}

func TestWarmScheduleGatesColdCloudPrewarm(t *testing.T) {
	// Monday 10:00 UTC is inside the weekday 08:00–18:00 window.
	inWindow := time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	// Sunday 10:00 UTC is outside weekdays.
	outWindow := time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)

	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
		for index := range cfg.Pools {
			pool := &cfg.Pools[index]
			if pool.Name != model.PoolLite {
				continue
			}
			for name, backendCfg := range pool.Backends {
				backendCfg.Enabled = false
				pool.Backends[name] = backendCfg
			}
			lambdaCfg := pool.Backends[model.BackendEC2]
			lambdaCfg.Enabled = true
			lambdaCfg.Healthy = true
			lambdaCfg.MaxRunners = 2
			lambdaCfg.WarmMin = 1
			lambdaCfg.WarmMax = 1
			lambdaCfg.WarmTTL = 15 * time.Minute
			lambdaCfg.WarmSchedule = &model.WarmScheduleConfig{
				Timezone: "UTC",
				Windows: []model.WarmWindowConfig{{
					Days:  []string{"mon", "tue", "wed", "thu", "fri"},
					Start: "08:00",
					End:   "18:00",
				}},
			}
			pool.Backends[model.BackendEC2] = lambdaCfg
		}
	})
	service.registry = backend.NewRegistry(
		testBackend{name: model.BackendARC},
		testBackend{name: model.BackendCodeBuild},
		testBackend{name: model.BackendCloudRun},
		testBackend{name: model.BackendAzureFunctions},
		testBackend{name: model.BackendAzureVM},
		testBackend{name: model.BackendGCE},
		counting,
	)

	service.now = func() time.Time { return inWindow }
	service.ReconcileWarmPools()
	if counting.provisionCount != 1 {
		t.Fatalf("expected warm provision inside schedule window, got %d", counting.provisionCount)
	}
	if got := len(filterWarmAllocations(service.store.List(), model.PoolLite, model.BackendEC2)); got != 1 {
		t.Fatalf("expected one warm allocation in window, got %d", got)
	}

	service.now = func() time.Time { return outWindow }
	service.ReconcileWarmPools()
	if got := len(filterWarmAllocations(service.store.List(), model.PoolLite, model.BackendEC2)); got != 0 {
		t.Fatalf("expected warm pool drained outside schedule window, got %d", got)
	}
}

func TestWarmPoolRespectsLiveCapacityFreeSlots(t *testing.T) {
	counting := &countingBackend{testBackend: testBackend{name: model.BackendGCE}}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for index := range cfg.Pools {
		pool := &cfg.Pools[index]
		if pool.Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		cloud := pool.Backends[model.BackendGCE]
		cloud.Enabled = true
		cloud.Healthy = true
		cloud.MaxRunners = 5
		cloud.WarmMin = 2
		cloud.WarmMax = 2
		pool.Backends[model.BackendGCE] = cloud
	}
	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		testBackend{name: model.BackendCodeBuild},
		testBackend{name: model.BackendLambda},
		testBackend{name: model.BackendAzureFunctions},
		testBackend{name: model.BackendAzureVM},
		testBackend{name: model.BackendEC2},
		counting,
	), nil)
	manager := capacity.NewManager()
	manager.Set(capacity.Snapshot{
		Backend: model.BackendGCE,
		Status: backend.CapacityStatus{
			MaxRunners:     5,
			ActiveRunners:  5,
			PendingRunners: 0,
			WarmRunners:    0,
		},
		UpdatedAt: time.Now(),
		Source:    "live",
	})
	service.SetCapacityManager(manager)

	service.ReconcileWarmPools()
	if counting.provisionCount != 0 {
		t.Fatalf("expected no warm provision when free_slots=0, got %d", counting.provisionCount)
	}

	manager.Set(capacity.Snapshot{
		Backend: model.BackendGCE,
		Status: backend.CapacityStatus{
			MaxRunners:     5,
			ActiveRunners:  4,
			PendingRunners: 0,
			WarmRunners:    0,
		},
		UpdatedAt: time.Now(),
		Source:    "live",
	})
	service.ReconcileWarmPools()
	if counting.provisionCount != 1 {
		t.Fatalf("expected single warm provision limited by free_slots=1, got %d", counting.provisionCount)
	}
}

func TestAutoAllocatePrefersWarmColdCloudBackend(t *testing.T) {
	// With ARC disabled, auto selection should still prefer the warm EC2 pool.
	lambda := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		arc := pool.Backends[model.BackendARC]
		arc.Enabled = false
		arc.Healthy = true
		arc.MaxRunners = 4
		arc.Weight = 100
		pool.Backends[model.BackendARC] = arc

		cfg := pool.Backends[model.BackendEC2]
		cfg.Enabled = true
		cfg.Healthy = true
		cfg.MaxRunners = 2
		cfg.Weight = 1
		cfg.WarmMin = 1
		cfg.WarmMax = 1
		pool.Backends[model.BackendEC2] = cfg
	}, lambda)
	// Register ARC as a real test backend and keep the counting EC2 last.
	service.registry = backend.NewRegistry(
		testBackend{name: model.BackendARC},
		testBackend{name: model.BackendCodeBuild},
		testBackend{name: model.BackendCloudRun},
		testBackend{name: model.BackendAzureFunctions},
		testBackend{name: model.BackendAzureVM},
		testBackend{name: model.BackendGCE},
		lambda,
	)

	service.ReconcileWarmPools()
	if lambda.provisionCount != 1 {
		t.Fatalf("expected ec2 warm prewarm, got %d", lambda.provisionCount)
	}

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendEC2 {
		t.Fatalf("expected auto allocate to prefer warm ec2, got %s", allocation.SelectedBackend)
	}
	if allocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
		t.Fatalf("expected warm launch mode, got %q", allocation.Metadata[backend.MetadataLaunchModeKey])
	}
}

type delayedBackend struct {
	testBackend
	delay          time.Duration
	provisionCount int
}

func (b *delayedBackend) Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	b.provisionCount++
	if b.delay > 0 {
		timer := time.NewTimer(b.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return backend.ProvisionedRunner{}, ctx.Err()
		case <-timer.C:
		}
	}
	return b.testBackend.Provision(ctx, request, allocation)
}

func TestWarmPoolReducesAllocateReadyLatencySmoke(t *testing.T) {
	// Smoke: warm hit must skip cold Provision delay so p95 ready time collapses.
	const coldDelay = 40 * time.Millisecond
	const samples = 8

	coldBackend := &delayedBackend{testBackend: testBackend{name: model.BackendEC2}, delay: coldDelay}
	warmBackend := &delayedBackend{testBackend: testBackend{name: model.BackendEC2}, delay: coldDelay}

	measure := func(withWarm bool, impl *delayedBackend) []time.Duration {
		service := newServiceWithBrokerConfig(func(cfg *model.BrokerConfig) {
			for index := range cfg.Pools {
				pool := &cfg.Pools[index]
				if pool.Name != model.PoolLite {
					continue
				}
				for name, backendCfg := range pool.Backends {
					backendCfg.Enabled = false
					pool.Backends[name] = backendCfg
				}
				cfgBackend := pool.Backends[model.BackendEC2]
				cfgBackend.Enabled = true
				cfgBackend.Healthy = true
				cfgBackend.MaxRunners = samples + 2
				if withWarm {
					cfgBackend.WarmMin = 1
					cfgBackend.WarmMax = 1
				}
				pool.Backends[model.BackendEC2] = cfgBackend
			}
		})
		service.registry = backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureVM},
			testBackend{name: model.BackendGCE},
			impl,
		)
		latencies := make([]time.Duration, 0, samples)
		for i := 0; i < samples; i++ {
			if withWarm {
				service.ReconcileWarmPools()
			}
			start := time.Now()
			allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
				Pool:       model.PoolLite,
				JobTimeout: 5 * time.Minute,
			})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("allocate #%d failed: %v", i+1, err)
			}
			if withWarm && allocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
				t.Fatalf("allocate #%d expected warm launch, got %q", i+1, allocation.Metadata[backend.MetadataLaunchModeKey])
			}
			if !withWarm && allocation.Metadata[backend.MetadataLaunchModeKey] != launchModeCold {
				t.Fatalf("allocate #%d expected cold launch, got %q", i+1, allocation.Metadata[backend.MetadataLaunchModeKey])
			}
			latencies = append(latencies, elapsed)
			service.Cancel(context.Background(), allocation.ID)
		}
		return latencies
	}

	coldLatencies := measure(false, coldBackend)
	warmLatencies := measure(true, warmBackend)

	p95 := func(values []time.Duration) time.Duration {
		sorted := append([]time.Duration(nil), values...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		idx := int(float64(len(sorted)-1) * 0.95)
		return sorted[idx]
	}
	coldP95 := p95(coldLatencies)
	warmP95 := p95(warmLatencies)
	if warmP95 >= coldP95/2 {
		t.Fatalf("expected warm p95 (%v) to be substantially lower than cold p95 (%v); warm=%v cold=%v",
			warmP95, coldP95, warmLatencies, coldLatencies)
	}
	if warmP95 >= coldDelay/2 {
		t.Fatalf("expected warm p95 %v well below cold delay %v", warmP95, coldDelay)
	}
}

func TestAlwaysOnWarmProvisionableBackends(t *testing.T) {
	allow := []struct {
		name model.BackendName
		cfg  model.BackendConfig
	}{
		{model.BackendARC, model.BackendConfig{}},
		{model.BackendKubernetes, model.BackendConfig{}},
		{model.BackendName("kubernetes-primary"), model.BackendConfig{Driver: "kubernetes"}},
		{model.BackendEC2, model.BackendConfig{}},
		{model.BackendGCE, model.BackendConfig{}},
		{model.BackendAzureVM, model.BackendConfig{SecretRef: "uecb-azure-vm"}},
		{model.BackendARC, model.BackendConfig{Driver: "kubernetes"}},
	}
	for _, tc := range allow {
		if !isWarmProvisionableBackend(tc.name, tc.cfg) {
			t.Fatalf("%s %+v should be warm provisionable", tc.name, tc.cfg)
		}
	}
	refuse := []struct {
		name model.BackendName
		cfg  model.BackendConfig
	}{
		{model.BackendLambda, model.BackendConfig{}},
		{model.BackendCodeBuild, model.BackendConfig{}},
		{model.BackendCloudRun, model.BackendConfig{}},
		{model.BackendAzureFunctions, model.BackendConfig{}},
		{model.BackendDesktop, model.BackendConfig{}},
		{model.BackendAzureVM, model.BackendConfig{}},
		{model.BackendAzureVM, model.BackendConfig{AzureVM: &model.AzureVMBackendConfig{RunnerNames: []string{"worker-1"}}}},
		{model.BackendAzureVM, model.BackendConfig{SecretRef: "uecb-azure-vm", AzureVM: &model.AzureVMBackendConfig{RunnerNames: []string{"worker-1"}}}},
		{model.BackendName("kubernetes-primary"), model.BackendConfig{}},
	}
	for _, tc := range refuse {
		if isWarmProvisionableBackend(tc.name, tc.cfg) {
			t.Fatalf("%s %+v must not be warm provisionable", tc.name, tc.cfg)
		}
	}
}

func TestAllocateFailsWhenExternalBackendSecretIsMissing(t *testing.T) {
	cfg := config.Default()
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg
		lambdaCfg := cfg.Pools[index].Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendLambda] = lambdaCfg
		cloudCfg := cfg.Pools[index].Backends[model.BackendCloudRun]
		cloudCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendCloudRun] = cloudCfg
		azureCfg := cfg.Pools[index].Backends[model.BackendAzureFunctions]
		azureCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendAzureFunctions] = azureCfg
		ec2Cfg := cfg.Pools[index].Backends[model.BackendEC2]
		ec2Cfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendEC2] = ec2Cfg
		gceCfg := cfg.Pools[index].Backends[model.BackendGCE]
		gceCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendGCE] = gceCfg
	}

	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			codebuildbackend.New(cfg, missingSecretReader{}),
			lambdabackend.New(cfg, missingSecretReader{}),
			cloudbackend.New(cfg, missingSecretReader{}),
			azurebackend.New(cfg, missingSecretReader{}),
			azurevmbackend.New(cfg),
			ec2backend.New(cfg, missingSecretReader{}),
			gcebackend.New(cfg, missingSecretReader{}),
		),
		nil,
	)

	for _, backend := range []model.BackendName{
		model.BackendCodeBuild,
		model.BackendLambda,
		model.BackendCloudRun,
		model.BackendAzureFunctions,
		model.BackendEC2,
		model.BackendGCE,
	} {
		backend := backend
		_, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			Backend:    &backend,
			JobTimeout: 5 * time.Minute,
		})
		if err == nil {
			t.Fatalf("expected %s allocation to fail", backend)
		}
		if !strings.Contains(err.Error(), "secret not found") {
			t.Fatalf("expected secret error for %s, got %v", backend, err)
		}
	}
}

func TestCancelReleasesCapacity(t *testing.T) {
	service := newService()
	backend := model.BackendARC

	first, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backend,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}

	if _, ok := service.Cancel(context.Background(), first.ID); !ok {
		t.Fatal("expected cancel to succeed")
	}

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backend,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("expected capacity to be reusable after cancel: %v", err)
	}
}

func TestCancelIsIdempotent(t *testing.T) {
	service := newService()
	backendName := model.BackendARC
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &backendName,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	first, ok := service.Cancel(context.Background(), allocation.ID)
	if !ok || first.State != model.StateCanceled {
		t.Fatalf("first cancel failed: ok=%v state=%s", ok, first.State)
	}
	second, ok := service.Cancel(context.Background(), allocation.ID)
	if !ok || second.State != model.StateCanceled {
		t.Fatalf("second cancel should remain idempotent: ok=%v state=%s", ok, second.State)
	}
	if second.ID != first.ID {
		t.Fatalf("expected same allocation id, got %s vs %s", second.ID, first.ID)
	}
}

func TestCancelDuringProvisionCleansUpRunner(t *testing.T) {
	cfg := config.Default()
	// Pin full pool to a single blocking ARC backend with one slot.
	cfg.Pools[0].Backends = map[model.BackendName]model.BackendConfig{
		model.BackendARC: {
			Enabled:    true,
			Healthy:    true,
			MaxRunners: 1,
			Template:   "arc-full",
		},
	}

	blocker := &blockingProvisionBackend{
		testBackend: testBackend{name: model.BackendARC},
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	service := NewService(cfg, backend.NewRegistry(blocker), nil)

	type allocateResult struct {
		status model.AllocationStatus
		err    error
	}
	resultCh := make(chan allocateResult, 1)
	go func() {
		status, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolFull,
			JobTimeout: 5 * time.Minute,
		})
		resultCh <- allocateResult{status: status, err: err}
	}()

	select {
	case <-blocker.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provision to start")
	}

	// Discover the reserved allocation id while provision is blocked.
	var allocationID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, status := range service.store.List() {
			if status.State == model.StateReserved {
				allocationID = status.ID
				break
			}
		}
		if allocationID != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if allocationID == "" {
		t.Fatal("expected reserved allocation while provision is in flight")
	}

	canceled, ok := service.Cancel(context.Background(), allocationID)
	if !ok {
		t.Fatal("cancel should succeed during provision")
	}
	if canceled.State != model.StateCanceled {
		t.Fatalf("expected canceled state, got %s", canceled.State)
	}

	// Let provision complete; ready commit must lose to cancel and trigger cleanup.
	close(blocker.release)

	var result allocateResult
	select {
	case result = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for allocate to return")
	}
	if result.err == nil {
		t.Fatal("expected allocate to fail after cancel during provision")
	}
	if !errors.Is(result.err, ErrAllocationCanceled) {
		t.Fatalf("expected ErrAllocationCanceled, got %v", result.err)
	}

	// Allocation must remain canceled (not overwritten to ready).
	final, ok := service.Get(allocationID)
	if !ok {
		t.Fatal("allocation should still exist")
	}
	if final.State != model.StateCanceled {
		t.Fatalf("expected final state canceled, got %s", final.State)
	}
	if final.RunnerLabel != "" {
		t.Fatalf("canceled allocation must not keep a live runner label, got %q", final.RunnerLabel)
	}

	blocker.mu.Lock()
	cleanupCount := blocker.cleanupCount
	lastCleanup := blocker.lastCleanup
	blocker.mu.Unlock()
	if cleanupCount < 1 {
		t.Fatal("expected cleanup after late provision success")
	}
	if lastCleanup.RunnerLabel == "" {
		t.Fatal("cleanup must receive the provisioned runner label")
	}
	if !strings.Contains(lastCleanup.RunnerLabel, allocationID) {
		t.Fatalf("expected cleanup label to include allocation id, got %q", lastCleanup.RunnerLabel)
	}

	// Capacity must be reusable after cancel-during-provision.
	// Swap in a non-blocking backend so the follow-up allocate does not hang.
	service.registry = backend.NewRegistry(testBackend{name: model.BackendARC})
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("expected capacity reusable after cancel-during-provision: %v", err)
	}
}

func TestCancelAfterReadyStillCleansUp(t *testing.T) {
	cfg := config.Default()
	arcCfg := cfg.Pools[0].Backends[model.BackendARC]
	arcCfg.MaxRunners = 1
	cfg.Pools[0].Backends[model.BackendARC] = arcCfg

	cleanupCount := 0
	var lastCleanup model.AllocationStatus
	service := NewService(
		cfg,
		backend.NewRegistry(&testCleanupBackend{
			testBackend:  testBackend{name: model.BackendARC},
			cleanupCount: &cleanupCount,
			lastCleanup:  &lastCleanup,
		}),
		nil,
	)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.State != model.StateReady || allocation.RunnerLabel == "" {
		t.Fatalf("expected ready allocation with label, got state=%s label=%q", allocation.State, allocation.RunnerLabel)
	}

	canceled, ok := service.Cancel(context.Background(), allocation.ID)
	if !ok || canceled.State != model.StateCanceled {
		t.Fatalf("cancel failed: ok=%v state=%s", ok, canceled.State)
	}
	if cleanupCount < 1 {
		t.Fatal("expected cleanup on cancel after ready")
	}
	if lastCleanup.RunnerLabel != allocation.RunnerLabel {
		t.Fatalf("cleanup label=%q want %q", lastCleanup.RunnerLabel, allocation.RunnerLabel)
	}

	// Duplicate cancel remains idempotent (may or may not re-run cleanup).
	again, ok := service.Cancel(context.Background(), allocation.ID)
	if !ok || again.State != model.StateCanceled {
		t.Fatalf("duplicate cancel failed: ok=%v state=%s", ok, again.State)
	}
}

func TestCompleteMarksAllocationCompletedAndReleasesCapacity(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolFull {
			return
		}
		arcCfg := pool.Backends[model.BackendARC]
		arcCfg.MaxRunners = 1
		pool.Backends[model.BackendARC] = arcCfg
	})
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	completed, ok, err := service.Complete(context.Background(), allocation.ID, completionRequest{State: "completed"})
	if err != nil {
		t.Fatalf("first completion failed: %v", err)
	}
	if !ok {
		t.Fatal("expected first completion to succeed")
	}
	if completed.State != model.StateCompleted {
		t.Fatalf("expected completed state, got %s", completed.State)
	}

	// Duplicate completion must remain idempotent and not break capacity accounting.
	duplicate, ok, err := service.Complete(context.Background(), allocation.ID, completionRequest{State: "completed"})
	if err != nil {
		t.Fatalf("duplicate completion failed: %v", err)
	}
	if !ok {
		t.Fatal("expected duplicate completion to return true")
	}
	if duplicate.State != model.StateCompleted {
		t.Fatalf("expected duplicate completion state to remain completed, got %s", duplicate.State)
	}

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("expected capacity to be reusable after completion callback: %v", err)
	}
}

func TestCompleteRejectsUnknownState(t *testing.T) {
	service := newService()
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	_, _, completeErr := service.Complete(context.Background(), allocation.ID, completionRequest{State: "not-a-state"})
	if completeErr == nil {
		t.Fatal("expected unknown completion state to fail")
	}
	if !errors.Is(completeErr, ErrInvalidCompletionState) {
		t.Fatalf("expected ErrInvalidCompletionState, got: %v", completeErr)
	}
}

func TestCompleteReturnsTerminalErrorWhenAlreadyTerminal(t *testing.T) {
	service := newService()
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	failed, _, err := service.Complete(context.Background(), allocation.ID, completionRequest{State: "failed"})
	if err != nil {
		t.Fatalf("failed completion failed: %v", err)
	}
	if failed.State != model.StateFailed {
		t.Fatalf("expected failed state, got %s", failed.State)
	}

	if _, _, err = service.Complete(context.Background(), allocation.ID, completionRequest{State: "completed"}); err == nil || !errors.Is(err, ErrAllocationAlreadyCompleted) {
		t.Fatalf("expected terminal state completion error, got %v", err)
	}
}

func TestSweepExpiredMarksReadyAllocationsExpired(t *testing.T) {
	service := newService()
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	expired := service.SweepExpired(time.Unix(1100, 0))
	if expired != 1 {
		t.Fatalf("expected 1 expired allocation, got %d", expired)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok {
		t.Fatal("allocation disappeared after sweep")
	}

	if updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got %s", updated.State)
	}
	if !strings.Contains(updated.Error, "without finalize") {
		t.Fatalf("expected stale-without-finalize message, got %q", updated.Error)
	}
}

type recordingObserver struct {
	noopObserver
	orphanActions  []string
	labelGarbage   []string
	staleSnapshots [][]staleRunnerLabelSnapshot
	expiredEvents  []string
	idleSnapshots  [][]idleRunnerSnapshot
}

func (o *recordingObserver) ObserveAllocationExpired(pool model.PoolName, backend model.BackendName, reason string) {
	o.expiredEvents = append(o.expiredEvents, string(pool)+":"+string(backend)+":"+reason)
}

func (o *recordingObserver) ObserveOrphanCleanup(_ model.PoolName, _ model.BackendName, action string) {
	o.orphanActions = append(o.orphanActions, action)
}

func (o *recordingObserver) ObserveLabelGarbage(_ model.PoolName, _ model.BackendName, result string) {
	o.labelGarbage = append(o.labelGarbage, result)
}

func (o *recordingObserver) ObserveStaleRunnerLabels(snapshots []staleRunnerLabelSnapshot) {
	// Copy so later resets cannot mutate recorded history.
	cp := append([]staleRunnerLabelSnapshot(nil), snapshots...)
	o.staleSnapshots = append(o.staleSnapshots, cp)
}

func (o *recordingObserver) ObserveIdleRunners(snapshots []idleRunnerSnapshot) {
	cp := append([]idleRunnerSnapshot(nil), snapshots...)
	o.idleSnapshots = append(o.idleSnapshots, cp)
}

func TestSweepExpiredReclaimsStaleRunnerLabelsWithMetrics(t *testing.T) {
	cfg := config.Default()
	cleanupCalled := false
	observer := &recordingObserver{}

	service := NewService(
		cfg,
		backend.NewRegistry(
			&testCleanupBackend{
				testBackend: testBackend{name: model.BackendARC},
				cleanupSeen: &cleanupCalled,
			},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
		),
		nil,
	)
	service.SetObserver(observer)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if strings.TrimSpace(allocation.RunnerLabel) == "" {
		t.Fatal("expected runner label on allocation")
	}

	// Before the sweep, an overdue ready allocation should surface as stale.
	stale := staleRunnerLabelSnapshots([]model.AllocationStatus{allocation}, time.Unix(1040, 0))
	if len(stale) != 1 || stale[0].Phase != stalePhaseOverdue || stale[0].Count != 1 {
		t.Fatalf("expected one overdue stale label, got %+v", stale)
	}

	// Hard kill / missing finalize: job timeout elapses with no complete callback.
	swept := service.SweepExpired(time.Unix(1040, 0))
	if swept != 1 {
		t.Fatalf("expected 1 stale allocation reclaimed, got %d", swept)
	}
	if !cleanupCalled {
		t.Fatal("expected backend cleanup for stale runner label")
	}
	if len(observer.orphanActions) != 1 || observer.orphanActions[0] != orphanActionExpired {
		t.Fatalf("expected orphan expired action, got %v", observer.orphanActions)
	}
	if len(observer.labelGarbage) != 1 || observer.labelGarbage[0] != labelGarbageReclaimed {
		t.Fatalf("expected label garbage reclaimed, got %v", observer.labelGarbage)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok {
		t.Fatal("allocation disappeared after sweep")
	}
	if updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got %s", updated.State)
	}

	// Finalize path must not inflate label-garbage metrics.
	observer2 := &recordingObserver{}
	service2 := NewService(
		cfg,
		backend.NewRegistry(
			&testCleanupBackend{testBackend: testBackend{name: model.BackendARC}},
		),
		nil,
	)
	service2.SetObserver(observer2)
	allocation2, err := service2.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if _, _, err := service2.Complete(context.Background(), allocation2.ID, completionRequest{State: "completed"}); err != nil {
		t.Fatalf("complete failed: %v", err)
	}
	if len(observer2.orphanActions) != 0 {
		t.Fatalf("finalize must not record orphan cleanup actions, got %v", observer2.orphanActions)
	}
	if len(observer2.labelGarbage) != 0 {
		t.Fatalf("finalize must not record label garbage, got %v", observer2.labelGarbage)
	}
}

type reapedObserver struct {
	noopObserver
	mu     sync.Mutex
	reaped []string
}

func (o *reapedObserver) ObserveAllocationReaped(pool model.PoolName, backend model.BackendName, result string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reaped = append(o.reaped, fmt.Sprintf("%s/%s/%s", pool, backend, result))
}

func TestSweepExpiredRespectsGracePeriod(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.OrphanCleanup.GracePeriod = 30 * time.Second
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
		),
		nil,
	)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	observer := &reapedObserver{}
	service.SetObserver(observer)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	// Past job_timeout but still within grace: do not reap.
	if got := service.SweepExpired(time.Unix(1020, 0)); got != 0 {
		t.Fatalf("expected no reaps inside grace, got %d", got)
	}
	if updated, ok := service.Get(allocation.ID); !ok || updated.State != model.StateReady {
		t.Fatalf("expected ready during grace, got ok=%v state=%v", ok, updated.State)
	}

	// After job_timeout + grace: reap and free capacity.
	if got := service.SweepExpired(time.Unix(1040, 0)); got != 1 {
		t.Fatalf("expected 1 reaped allocation after grace, got %d", got)
	}
	updated, ok := service.Get(allocation.ID)
	if !ok {
		t.Fatal("allocation disappeared after reaper")
	}
	if updated.State != model.StateExpired {
		t.Fatalf("expected expired state after grace, got %s", updated.State)
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if len(observer.reaped) != 1 || observer.reaped[0] != "full/arc/expired" {
		t.Fatalf("expected reaped metric observation, got %#v", observer.reaped)
	}
}

func TestSweepExpiredReleasesMaxRunnersCapacity(t *testing.T) {
	cfg := config.Default()
	arc := cfg.Pools[0].Backends[model.BackendARC]
	arc.MaxRunners = 1
	cfg.Pools[0].Backends[model.BackendARC] = arc

	service := NewService(
		cfg,
		backend.NewRegistry(testBackend{name: model.BackendARC}),
		nil,
	)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	first, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("first allocate failed: %v", err)
	}
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	}); err == nil {
		t.Fatal("expected second allocate to fail while capacity is held")
	}

	if got := service.SweepExpired(time.Unix(1011, 0)); got != 1 {
		t.Fatalf("expected reaper to free first allocation, got %d", got)
	}
	if updated, ok := service.Get(first.ID); !ok || updated.State != model.StateExpired {
		t.Fatalf("expected first allocation expired, got ok=%v state=%v", ok, updated.State)
	}

	second, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate after reaper should succeed: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("expected a new allocation after capacity was reaped")
	}
}

func TestSweepExpiredInvokesProviderCleanup(t *testing.T) {
	cfg := config.Default()
	cleanupCalled := false
	service := NewService(
		cfg,
		backend.NewRegistry(
			&testCleanupBackend{
				testBackend: testBackend{name: model.BackendARC},
				cleanupSeen: &cleanupCalled,
			},
		),
		nil,
	)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if got := service.SweepExpired(time.Unix(1010, 0)); got != 1 {
		t.Fatalf("expected 1 reaped allocation, got %d", got)
	}
	if !cleanupCalled {
		t.Fatal("expected provider cleanup hook on reaped allocation")
	}
	if updated, ok := service.Get(allocation.ID); !ok || updated.State != model.StateExpired {
		t.Fatalf("expected expired allocation, got ok=%v state=%v", ok, updated.State)
	}
}

func TestSweepExpiredMarksReadyAllocationsQuarantinedWhenEnabled(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.OrphanCleanup.Enabled = true
	cfg.Broker.OrphanCleanup.QuarantineTTL = 10 * time.Second

	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			testBackend{name: model.BackendCodeBuild},
			testBackend{name: model.BackendLambda},
			testBackend{name: model.BackendCloudRun},
			testBackend{name: model.BackendAzureFunctions},
		),
		nil,
	)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	swept := service.SweepExpired(time.Unix(1015, 0))
	if swept != 1 {
		t.Fatalf("expected 1 allocation to be swept, got %d", swept)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok {
		t.Fatal("allocation disappeared after sweep")
	}
	if updated.State != model.StateQuarantined {
		t.Fatalf("expected quarantined state, got %s", updated.State)
	}
	expectedExpiry := time.Unix(1015, 0).Add(10 * time.Second)
	if !updated.ExpiresAt.Equal(expectedExpiry) {
		t.Fatalf("expected quarantine expiry %s, got %s", expectedExpiry, updated.ExpiresAt)
	}

	service.SweepExpired(time.Unix(1025, 0))
	if updated, ok = service.Get(allocation.ID); !ok {
		t.Fatal("allocation disappeared after quarantine expiry")
	}
	if updated.State != model.StateExpired {
		t.Fatalf("expected expiry to clear quarantine, got %s", updated.State)
	}
	if !strings.Contains(updated.Error, "quarantine expired") {
		t.Fatalf("expected quarantine-expired message, got %q", updated.Error)
	}
}

func TestSweepExpiredQuarantinePathRecordsOrphanMetrics(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.OrphanCleanup.Enabled = true
	cfg.Broker.OrphanCleanup.QuarantineTTL = 10 * time.Second
	observer := &recordingObserver{}
	counting := &countingCleanupBackend{testBackend: testBackend{name: model.BackendARC}}

	service := NewService(cfg, backend.NewRegistry(counting), nil)
	service.SetObserver(observer)
	service.now = func() time.Time { return time.Unix(1000, 0) }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if n := service.SweepExpired(time.Unix(1015, 0)); n != 1 {
		t.Fatalf("expected quarantine sweep count 1, got %d", n)
	}
	updated, ok := service.Get(allocation.ID)
	if !ok || updated.State != model.StateQuarantined {
		t.Fatalf("expected quarantined allocation, got %+v ok=%v", updated, ok)
	}
	stale := staleRunnerLabelSnapshots([]model.AllocationStatus{updated}, time.Unix(1015, 0))
	if len(stale) != 1 || stale[0].Phase != stalePhaseQuarantined {
		t.Fatalf("expected quarantined stale snapshot, got %+v", stale)
	}
	if counting.calls != 1 {
		t.Fatalf("expected cleanup on quarantine, got %d", counting.calls)
	}
	if len(observer.orphanActions) != 1 || observer.orphanActions[0] != orphanActionQuarantined {
		t.Fatalf("expected quarantined orphan action, got %v", observer.orphanActions)
	}

	if n := service.SweepExpired(time.Unix(1025, 0)); n != 1 {
		t.Fatalf("expected quarantine expiry count 1, got %d", n)
	}
	if counting.calls != 2 {
		t.Fatalf("expected cleanup retry on quarantine expiry, got %d", counting.calls)
	}
	if len(observer.orphanActions) != 2 || observer.orphanActions[1] != orphanActionQuarantineExpired {
		t.Fatalf("expected quarantine_expired action, got %v", observer.orphanActions)
	}
}

type countingCleanupBackend struct {
	testBackend
	calls int
}

func (b *countingCleanupBackend) Cleanup(_ context.Context, _ model.AllocationStatus) error {
	b.calls++
	return nil
}

func TestCompleteReturnsNotFoundForMissingAllocation(t *testing.T) {
	restartService := newService()
	service := newService()
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if _, ok, err := restartService.Complete(context.Background(), allocation.ID, completionRequest{State: "completed"}); err != nil || ok {
		t.Fatalf("expected missing allocation on restart-like service, got ok=%v err=%v", ok, err)
	}
}

func TestCompleteHandlesCleanupFailureWithoutBlocking(t *testing.T) {
	cfg := config.Default()
	arcCfg := cfg.Pools[0].Backends[model.BackendARC]
	arcCfg.MaxRunners = 1
	cfg.Pools[0].Backends[model.BackendARC] = arcCfg
	cleanupCalled := false

	service := NewService(
		cfg,
		backend.NewRegistry(
			&testCleanupBackend{
				testBackend: testBackend{name: model.BackendARC},
				failCleanup: true,
				cleanupSeen: &cleanupCalled,
			},
		),
		nil,
	)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	updated, ok, err := service.Complete(context.Background(), allocation.ID, completionRequest{State: "failed", Error: "runner crashed"})
	if err != nil {
		t.Fatalf("completion failed: %v", err)
	}
	if !ok {
		t.Fatal("expected completion to return true")
	}
	if updated.State != model.StateFailed {
		t.Fatalf("expected failed state, got %s", updated.State)
	}
	if !cleanupCalled {
		t.Fatal("expected cleanup hook to run even with failures")
	}
}

func TestAllocateFailsWhenHealthCheckFails(t *testing.T) {
	service := NewService(
		config.Default(),
		backend.NewRegistry(testBackend{name: model.BackendARC}),
		func(context.Context) error { return context.DeadlineExceeded },
	)

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull}); err != context.DeadlineExceeded {
		t.Fatalf("expected health check failure, got %v", err)
	}
}

func TestAllocateKeepsExistingBehaviorWhenCapabilitiesAreEmpty(t *testing.T) {
	service := newService()

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"", "  "},
		ExcludedCapabilities: []string{},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected ARC backend, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateFiltersBackendsByRequiredCapabilities(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Capabilities = []string{"gpu", "region:aws-us-east-1"}
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"GPU"},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild backend, got %s", allocation.SelectedBackend)
	}

	if got := allocation.Metadata[backend.MetadataCapabilitiesKey]; got != "gpu,region:aws-us-east-1" {
		t.Fatalf("unexpected capability metadata: %q", got)
	}
}

func TestAllocateRoutesDockerCapabilityToDockerBackend(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, cfg := range pool.Backends {
			cfg.Enabled = false
			pool.Backends[name] = cfg
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Capabilities = []string{"region:aws-us-east-1"}
		pool.Backends[model.BackendLambda] = lambdaCfg
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Capabilities = []string{"docker", "region:aws-us-east-1"}
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"docker"},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected docker-capable codebuild backend, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateRoutesWindowsArm64AliasesToMatchingBackend(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, cfg := range pool.Backends {
			cfg.Enabled = false
			pool.Backends[name] = cfg
		}
		// Default Linux/amd64 fleet remains available but must not match.
		arcCfg := pool.Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.Capabilities = []string{"os:linux", "arch:amd64", "cluster-local", "docker"}
		pool.Backends[model.BackendARC] = arcCfg

		windowsCfg := pool.Backends[model.BackendAzureVM]
		windowsCfg.Enabled = true
		windowsCfg.MaxRunners = 2
		windowsCfg.Capabilities = []string{"windows", "arm64", "vm", "cloud:azure"}
		windowsCfg.RunnerLabel = "windows-arm64-runners"
		pool.Backends[model.BackendAzureVM] = windowsCfg
	})

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"Windows", "ARM64"},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendAzureVM {
		t.Fatalf("expected azure-vm windows/arm64 backend, got %s", allocation.SelectedBackend)
	}

	// Canonical tags should also match the same backend.
	allocation, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"os:windows", "arch:arm64"},
	})
	if err != nil {
		t.Fatalf("allocate with canonical tags failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendAzureVM {
		t.Fatalf("expected azure-vm for canonical os/arch tags, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateRejectsWindowsRequestWhenOnlyLinuxBackendsExist(t *testing.T) {
	service := newService()

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"os:windows"},
	})
	if !errors.Is(err, ErrNoMatchingBackendCapabilities) {
		t.Fatalf("expected capability mismatch error, got %v", err)
	}
}

func TestAllocateMatchesDefaultLinuxAmd64PlatformTags(t *testing.T) {
	service := newService()

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"linux", "x64"},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.SelectedBackend != model.BackendARC && allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected a default linux/amd64 backend, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateAzureVMReturnsConfiguredRunnerLabel(t *testing.T) {
	cfg := config.Default()
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[index].Backends {
			backendCfg.Enabled = false
			cfg.Pools[index].Backends[name] = backendCfg
		}
		azureVMCfg := cfg.Pools[index].Backends[model.BackendAzureVM]
		azureVMCfg.Enabled = true
		azureVMCfg.RunnerLabel = "replace-with-private-azure-vm-runner-label"
		cfg.Pools[index].Backends[model.BackendAzureVM] = azureVMCfg
	}
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			azurevmbackend.New(cfg),
		),
		nil,
	)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"docker", "vm", "cloud:azure"},
		JobTimeout:           30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendAzureVM {
		t.Fatalf("expected azure-vm backend, got %s", allocation.SelectedBackend)
	}
	if allocation.RunnerLabel != "replace-with-private-azure-vm-runner-label" {
		t.Fatalf("expected configured Azure VM runner label, got %q", allocation.RunnerLabel)
	}
}

func TestAllocateFiltersBackendsByExcludedCapabilities(t *testing.T) {
	service := newService()

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		ExcludedCapabilities: []string{"cluster-local"},
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	if allocation.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild backend, got %s", allocation.SelectedBackend)
	}
}

func TestAllocateReturnsClearErrorWhenNoBackendMatchesCapabilities(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, cfg := range pool.Backends {
			cfg.Capabilities = nil
			pool.Backends[name] = cfg
		}
	})

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"gpu"},
	})
	if !errors.Is(err, ErrNoMatchingBackendCapabilities) {
		t.Fatalf("expected capability mismatch error, got %v", err)
	}
}

func TestAllocateTreatsMissingCapabilityMetadataAsEmptySet(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, cfg := range pool.Backends {
			cfg.Capabilities = nil
			pool.Backends[name] = cfg
		}
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Capabilities = nil
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		RequiredCapabilities: []string{"region:aws-us-east-1"},
	})
	if !errors.Is(err, ErrNoMatchingBackendCapabilities) {
		t.Fatalf("expected capability mismatch error, got %v", err)
	}
}

func TestAllocateRejectsPinnedBackendThatFailsCapabilityFilter(t *testing.T) {
	service := newService()
	pinned := model.BackendARC

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:                 model.PoolLite,
		Backend:              &pinned,
		ExcludedCapabilities: []string{"cluster-local"},
	})
	if !errors.Is(err, ErrNoMatchingBackendCapabilities) {
		t.Fatalf("expected capability mismatch error, got %v", err)
	}
	if !strings.Contains(err.Error(), "pinned backend") {
		t.Fatalf("expected pinned backend error context, got %v", err)
	}
}

func TestAllocateEnforcesTenantQuotas(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.FairShare.Enabled = true
		pool.FairShare.Quotas = map[string]int{
			"limited-tenant": 1,
		}

		arcCfg := pool.Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 4
		pool.Backends[model.BackendARC] = arcCfg
	})

	// First allocation for limited-tenant should succeed
	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:   model.PoolLite,
		Tenant: "limited-tenant",
	})
	if err != nil {
		t.Fatalf("first allocate failed: %v", err)
	}

	// Second allocation for limited-tenant should be rejected
	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:   model.PoolLite,
		Tenant: "limited-tenant",
	})
	if !errors.Is(err, scheduler.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
}

func TestAllocateSoftReservesKeepHighPriorityCapacityUnderLowPriorityLoad(t *testing.T) {
	// Acceptance: concurrent low-priority load does not block high-priority within policy.
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		pool.FairShare.Enabled = true
		pool.FairShare.PriorityClasses = map[string]int{
			string(model.PriorityClassSmoke):  1,
			string(model.PriorityClassPR):     2,
			string(model.PriorityClassDeploy): 3,
		}
		pool.FairShare.SoftReserves = map[string]int{
			string(model.PriorityClassDeploy): 1,
		}
		// Single backend so soft-reserve policy is unambiguous.
		pool.Backends = map[model.BackendName]model.BackendConfig{
			model.BackendARC: {
				Enabled: true, Healthy: true, MaxRunners: 3,
				Capabilities: []string{"cluster-local"},
			},
		}
	})

	// Fill all non-reserved slots with smoke (low) traffic.
	for i := 0; i < 2; i++ {
		_, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:          model.PoolLite,
			Tenant:        "repo/smoke",
			PriorityClass: string(model.PriorityClassSmoke),
			JobTimeout:    5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("smoke allocate #%d failed: %v", i+1, err)
		}
	}
	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:          model.PoolLite,
		Tenant:        "repo/smoke",
		PriorityClass: string(model.PriorityClassSmoke),
		JobTimeout:    5 * time.Minute,
	})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected smoke to hit soft-reserve wall, got %v", err)
	}

	// Deploy (high) still gets the soft-reserved slot.
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:          model.PoolLite,
		Tenant:        "repo/deploy",
		PriorityClass: string(model.PriorityClassDeploy),
		JobTimeout:    5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("deploy allocate should use soft-reserved capacity: %v", err)
	}
	if allocation.PriorityClass != string(model.PriorityClassDeploy) {
		t.Fatalf("expected deploy priority metadata, got %q", allocation.PriorityClass)
	}
	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected arc, got %s", allocation.SelectedBackend)
	}
}

type capacityTestBackend struct {
	testBackend
	status backend.CapacityStatus
	err    error
	mu     sync.Mutex
}

func (b *capacityTestBackend) Capacity(context.Context) (backend.CapacityStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return backend.CapacityStatus{}, b.err
	}
	return b.status, nil
}

func (b *capacityTestBackend) setStatus(status backend.CapacityStatus) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status = status
}

func enableLiveCapacity(cfg *model.BrokerConfig) {
	cfg.Broker.LiveCapacity.Enabled = true
	cfg.Broker.LiveCapacity.FailureMode = "pass-through"
	cfg.Broker.LiveCapacity.RefreshInterval = time.Second
	cfg.Broker.LiveCapacity.StaleAfter = time.Minute
}

func TestLiveCapacitySkipsExhaustedBackend(t *testing.T) {
	codebuildCap := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status: backend.CapacityStatus{
			MaxRunners:    2,
			ActiveRunners: 2,
		},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 4
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 2
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
	}

	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		codebuildCap,
	), nil)
	manager := capacity.NewManager()
	service.SetCapacityManager(manager)
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    codebuildCap.status,
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})

	// Prefer codebuild by weight so without live capacity it would win.
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		cfg.Pools[i].Scheduler = "weighted-round-robin"
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Weight = 100
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Weight = 1
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
	}
	service = NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		codebuildCap,
	), nil)
	service.SetCapacityManager(manager)

	for i := 0; i < 2; i++ {
		status, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			JobTimeout: time.Minute,
		})
		if err != nil {
			t.Fatalf("allocate %d: %v", i, err)
		}
		if status.SelectedBackend != model.BackendARC {
			t.Fatalf("allocate %d: expected arc after codebuild exhausted, got %s", i, status.SelectedBackend)
		}
	}
}

func TestLiveCapacityBecomesRoutableWithoutRestart(t *testing.T) {
	codebuildCap := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status: backend.CapacityStatus{
			MaxRunners:    1,
			ActiveRunners: 1,
		},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			// Disable full pool arc so only lite is used.
			for name, backendCfg := range cfg.Pools[i].Backends {
				backendCfg.Enabled = false
				cfg.Pools[i].Backends[name] = backendCfg
			}
			continue
		}
		// Only codebuild enabled initially.
		for name, backendCfg := range cfg.Pools[i].Backends {
			backendCfg.Enabled = name == model.BackendCodeBuild
			if name == model.BackendCodeBuild {
				backendCfg.MaxRunners = 4
			}
			cfg.Pools[i].Backends[name] = backendCfg
		}
	}

	manager := capacity.NewManager()
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    codebuildCap.status,
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})
	service := NewService(cfg, backend.NewRegistry(codebuildCap), nil)
	service.SetCapacityManager(manager)

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	}); !errors.Is(err, ErrBackendLiveCapacity) {
		t.Fatalf("expected live capacity exhaustion, got %v", err)
	}

	// Provider regains capacity without config change.
	codebuildCap.setStatus(backend.CapacityStatus{MaxRunners: 2, ActiveRunners: 0})
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    backend.CapacityStatus{MaxRunners: 2, ActiveRunners: 0},
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})

	status, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("expected allocation after capacity recovery: %v", err)
	}
	if status.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild, got %s", status.SelectedBackend)
	}
}

func TestLiveCapacityPinnedError(t *testing.T) {
	codebuildCap := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status:      backend.CapacityStatus{MaxRunners: 1, ActiveRunners: 1},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 4
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Enabled = true
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
	}
	manager := capacity.NewManager()
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    codebuildCap.status,
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})
	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		codebuildCap,
	), nil)
	service.SetCapacityManager(manager)

	pinned := model.BackendCodeBuild
	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: time.Minute,
	})
	if !errors.Is(err, ErrBackendLiveCapacity) {
		t.Fatalf("expected pinned live capacity error, got %v", err)
	}
	if !strings.Contains(err.Error(), "pinned backend") {
		t.Fatalf("expected deterministic pinned error message, got %v", err)
	}
}

func TestLiveCapacityStalePassThroughAndBlock(t *testing.T) {
	codebuildCap := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status:      backend.CapacityStatus{MaxRunners: 1, ActiveRunners: 0},
	}

	t.Run("pass-through", func(t *testing.T) {
		cfg := config.Default()
		enableLiveCapacity(&cfg)
		cfg.Broker.LiveCapacity.FailureMode = "pass-through"
		for i := range cfg.Pools {
			if cfg.Pools[i].Name != model.PoolLite {
				continue
			}
			for name, backendCfg := range cfg.Pools[i].Backends {
				backendCfg.Enabled = name == model.BackendCodeBuild
				if name == model.BackendCodeBuild {
					backendCfg.MaxRunners = 2
				}
				cfg.Pools[i].Backends[name] = backendCfg
			}
		}
		manager := capacity.NewManager()
		manager.Set(capacity.Snapshot{
			Backend:   model.BackendCodeBuild,
			Status:    codebuildCap.status,
			UpdatedAt: time.Now().UTC().Add(-10 * time.Minute),
			Stale:     true,
			Source:    "live",
		})
		service := NewService(cfg, backend.NewRegistry(codebuildCap), nil)
		service.SetCapacityManager(manager)
		if _, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool: model.PoolLite, JobTimeout: time.Minute,
		}); err != nil {
			t.Fatalf("stale pass-through should use local capacity: %v", err)
		}
	})

	t.Run("block", func(t *testing.T) {
		cfg := config.Default()
		enableLiveCapacity(&cfg)
		cfg.Broker.LiveCapacity.FailureMode = "block"
		for i := range cfg.Pools {
			if cfg.Pools[i].Name != model.PoolLite {
				continue
			}
			for name, backendCfg := range cfg.Pools[i].Backends {
				backendCfg.Enabled = name == model.BackendCodeBuild
				if name == model.BackendCodeBuild {
					backendCfg.MaxRunners = 2
				}
				cfg.Pools[i].Backends[name] = backendCfg
			}
		}
		manager := capacity.NewManager()
		manager.Set(capacity.Snapshot{
			Backend:   model.BackendCodeBuild,
			Status:    codebuildCap.status,
			UpdatedAt: time.Now().UTC().Add(-10 * time.Minute),
			Stale:     true,
			Source:    "live",
		})
		service := NewService(cfg, backend.NewRegistry(codebuildCap), nil)
		service.SetCapacityManager(manager)
		if _, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool: model.PoolLite, JobTimeout: time.Minute,
		}); !errors.Is(err, ErrBackendLiveCapacity) {
			t.Fatalf("stale block should reject, got %v", err)
		}
	})
}

func TestLiveCapacityProviderRejectFallsBack(t *testing.T) {
	rejecting := &sequenceBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		errs: []error{
			backend.NewAllocationError(fmt.Errorf("no free slots"), backend.ErrBackendCapacityExhausted, true),
		},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	// Do not seed capacity cache as full so codebuild is selectable, then rejects at provision.
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.Weight = 100
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 2
		arcCfg.Weight = 1
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
		cfg.Pools[i].Scheduler = "weighted-round-robin"
	}
	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		rejecting,
	), nil)

	status, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("expected fallback after provider capacity reject: %v", err)
	}
	if status.SelectedBackend != model.BackendARC {
		t.Fatalf("expected arc fallback, got %s", status.SelectedBackend)
	}
}

func TestLiveCapacityRespectsLowerCeiling(t *testing.T) {
	codebuildCap := &capacityTestBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		status:      backend.CapacityStatus{MaxRunners: 1, ActiveRunners: 0},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[i].Backends {
			backendCfg.Enabled = name == model.BackendCodeBuild
			if name == model.BackendCodeBuild {
				backendCfg.MaxRunners = 5
			}
			cfg.Pools[i].Backends[name] = backendCfg
		}
	}
	manager := capacity.NewManager()
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    codebuildCap.status,
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})
	service := NewService(cfg, backend.NewRegistry(codebuildCap), nil)
	service.SetCapacityManager(manager)

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	}); err != nil {
		t.Fatalf("first allocate: %v", err)
	}
	// Second allocate should fail: provider max=1 even though config max=5.
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	}); !errors.Is(err, ErrBackendLiveCapacity) && !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected capacity ceiling error, got %v", err)
	}
}

func TestLiveCapacityDoesNotOverrideARCFirstWithFairShare(t *testing.T) {
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		cfg.Pools[i].FairShare.Enabled = true
		cfg.Pools[i].Scheduler = "round-robin"
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 4
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 4
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
	}
	manager := capacity.NewManager()
	// Both backends have free capacity.
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendARC,
		Status:    backend.CapacityStatus{MaxRunners: 4, ActiveRunners: 0},
		UpdatedAt: time.Now().UTC(), Source: "live",
	})
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendCodeBuild,
		Status:    backend.CapacityStatus{MaxRunners: 4, ActiveRunners: 0},
		UpdatedAt: time.Now().UTC(), Source: "live",
	})
	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		testBackend{name: model.BackendCodeBuild},
	), nil)
	service.SetCapacityManager(manager)

	// Load tenant-a onto arc.
	pinned := model.BackendARC
	for i := 0; i < 2; i++ {
		if _, err := service.Allocate(context.Background(), model.AllocationRequest{
			Pool: model.PoolLite, Backend: &pinned, Tenant: "tenant-a", JobTimeout: time.Minute,
		}); err != nil {
			t.Fatalf("seed allocate: %v", err)
		}
	}
	// ARC stays first even when fair-share sees more tenant usage there.
	status, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, Tenant: "tenant-b", JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("fair-share allocate: %v", err)
	}
	if status.SelectedBackend != model.BackendARC {
		t.Fatalf("expected ARC under ARC-first routing, got %s", status.SelectedBackend)
	}
}

func TestLiveCapacityWarmPoolStillConsumed(t *testing.T) {
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[i].Backends {
			if name == model.BackendEC2 {
				backendCfg.Enabled = true
				backendCfg.MaxRunners = 4
				backendCfg.WarmMin = 1
				backendCfg.WarmMax = 1
				backendCfg.WarmTTL = time.Hour
			} else {
				backendCfg.Enabled = false
			}
			cfg.Pools[i].Backends[name] = backendCfg
		}
	}
	manager := capacity.NewManager()
	// Provider free slots available.
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendEC2,
		Status:    backend.CapacityStatus{MaxRunners: 4, ActiveRunners: 0, WarmRunners: 0},
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})
	service := NewService(cfg, backend.NewRegistry(counting), nil)
	service.SetCapacityManager(manager)
	service.ReconcileWarmPools()

	status, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("warm allocate: %v", err)
	}
	if status.Metadata["launch_mode"] != launchModeWarm {
		t.Fatalf("expected warm launch, got metadata=%v", status.Metadata)
	}
	// Cold provision for warm preseed + no additional cold for consume.
	if counting.provisionCount != 1 {
		t.Fatalf("expected single warm provision, got %d", counting.provisionCount)
	}
}

func TestLiveCapacityConcurrentProviderReject(t *testing.T) {
	// Simulate concurrent reservations: first provision succeeds, second rejects capacity then falls back.
	codebuild := &sequenceBackend{
		testBackend: testBackend{name: model.BackendCodeBuild},
		errs: []error{
			nil,
			backend.NewAllocationError(fmt.Errorf("capacity"), backend.ErrBackendCapacityExhausted, true),
		},
	}
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[i].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.MaxRunners = 2
		cfg.Pools[i].Backends[model.BackendCodeBuild] = codebuildCfg
		arcCfg := cfg.Pools[i].Backends[model.BackendARC]
		arcCfg.Enabled = true
		arcCfg.MaxRunners = 2
		cfg.Pools[i].Backends[model.BackendARC] = arcCfg
	}
	// Pin first to codebuild, second unpinned after reject path uses fallback logic via sequential calls.
	service := NewService(cfg, backend.NewRegistry(
		testBackend{name: model.BackendARC},
		codebuild,
	), nil)

	pinned := model.BackendCodeBuild
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, Backend: &pinned, JobTimeout: time.Minute,
	}); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Second pinned fails deterministically on capacity reject without fallback when only one attempt rejects.
	// Use unpinned so fallback can engage after reject.
	codebuild.errs = []error{
		backend.NewAllocationError(fmt.Errorf("capacity"), backend.ErrBackendCapacityExhausted, true),
	}
	// Force selection of codebuild first via weight.
	for i := range service.cfg.Pools {
		if service.cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		service.cfg.Pools[i].Scheduler = "weighted-round-robin"
		cb := service.cfg.Pools[i].Backends[model.BackendCodeBuild]
		cb.Weight = 100
		service.cfg.Pools[i].Backends[model.BackendCodeBuild] = cb
		arc := service.cfg.Pools[i].Backends[model.BackendARC]
		arc.Weight = 1
		service.cfg.Pools[i].Backends[model.BackendARC] = arc
	}
	status, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool: model.PoolLite, JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("expected fallback after concurrent-style reject: %v", err)
	}
	if status.SelectedBackend != model.BackendARC {
		t.Fatalf("expected arc fallback, got %s", status.SelectedBackend)
	}
}

func TestBudgetExceededSkipsBackendAndUsesFallback(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 2
		lambdaCfg.Budget = model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 1}
		pool.Backends[model.BackendLambda] = lambdaCfg
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
	service.now = func() time.Time { return time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC) }

	first, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}
	if first.SelectedBackend != model.BackendLambda && first.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("unexpected backend %s", first.SelectedBackend)
	}

	// Force the first successful backend to be lambda so budget is consumed there.
	if first.SelectedBackend != model.BackendLambda {
		pinned := model.BackendLambda
		first, err = service.Allocate(context.Background(), model.AllocationRequest{
			Pool:       model.PoolLite,
			Backend:    &pinned,
			JobTimeout: 5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("pinned lambda allocation failed: %v", err)
		}
	}

	second, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("second allocation should fall back from over-budget lambda: %v", err)
	}
	if second.SelectedBackend != model.BackendCodeBuild {
		t.Fatalf("expected codebuild fallback, got %s", second.SelectedBackend)
	}
}

func TestBudgetExceededAllBackendsFailsClearly(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 2
		lambdaCfg.Budget = model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 1}
		pool.Backends[model.BackendLambda] = lambdaCfg
	})
	service.now = func() time.Time { return time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC) }

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if !errors.Is(err, ErrBackendBudgetExceeded) {
		t.Fatalf("expected budget exceeded error, got %v", err)
	}
	if !strings.Contains(err.Error(), "over budget") && !strings.Contains(err.Error(), "budget") {
		t.Fatalf("error should mention budget, got %v", err)
	}
}

func TestPinnedBackendOverBudgetFailsFast(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		lambdaCfg := pool.Backends[model.BackendLambda]
		lambdaCfg.Enabled = true
		lambdaCfg.Healthy = true
		lambdaCfg.MaxRunners = 2
		lambdaCfg.Budget = model.BudgetConfig{Enabled: true, MaxAllocationsDaily: 1}
		pool.Backends[model.BackendLambda] = lambdaCfg
		// Provide an alternate backend that must not be used for pinned requests.
		codebuildCfg := pool.Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		pool.Backends[model.BackendCodeBuild] = codebuildCfg
	})
	service.now = func() time.Time { return time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC) }

	pinned := model.BackendLambda
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	}); err != nil {
		t.Fatalf("first pinned allocation failed: %v", err)
	}

	_, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if !errors.Is(err, ErrBackendBudgetExceeded) {
		t.Fatalf("expected pinned over-budget error, got %v", err)
	}
	if !strings.Contains(err.Error(), "pinned backend") {
		t.Fatalf("expected pinned backend message, got %v", err)
	}
}

func TestBudgetExceededErrorsAreNotQueued(t *testing.T) {
	err := fmt.Errorf("all eligible backends for pool %q are over budget: %w", model.PoolLite, ErrBackendBudgetExceeded)
	if queueableError(err) {
		t.Fatal("budget exceeded errors must fail fast and not enter the admission queue")
	}
}

func TestServiceDesktopLiveCapacityTracksActiveRunners(t *testing.T) {
	cfg := config.Default()
	enableLiveCapacity(&cfg)
	for i := range cfg.Pools {
		if cfg.Pools[i].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[i].Backends {
			backendCfg.Enabled = false
			cfg.Pools[i].Backends[name] = backendCfg
		}
		cfg.Pools[i].Backends[model.BackendDesktop] = model.BackendConfig{
			Enabled:    true,
			Healthy:    true,
			MaxRunners: 1,
		}
	}

	desktop := desktopbackend.New(cfg)
	service := NewService(cfg, backend.NewRegistry(desktop), nil)
	manager := capacity.NewManager()
	service.SetCapacityManager(manager)

	// Step 1: Desktop is online and has 0 active runners -> Capacity reports 0 active, 1 free.
	capStatus, err := desktop.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop capacity: %v", err)
	}
	if capStatus.ActiveRunners != 0 || backend.FreeSlots(capStatus) != 1 {
		t.Fatalf("expected 0 active 1 free initially, got %+v", capStatus)
	}

	// Step 2: Allocate a runner via Service on desktop.
	pinned := model.BackendDesktop
	alloc, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate desktop: %v", err)
	}

	// Step 3: Desktop capacity now reports 1 active runner, 0 free slots.
	capStatus, err = desktop.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop capacity: %v", err)
	}
	if capStatus.ActiveRunners != 1 || backend.FreeSlots(capStatus) != 0 {
		t.Fatalf("expected 1 active 0 free while busy, got %+v", capStatus)
	}

	// Step 4: Refresh manager with desktop capacity and verify live capacity treats it as exhausted.
	manager.Set(capacity.Snapshot{
		Backend:   model.BackendDesktop,
		Status:    capStatus,
		UpdatedAt: time.Now().UTC(),
		Source:    "live",
	})

	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if !errors.Is(err, ErrBackendLiveCapacity) {
		t.Fatalf("expected ErrBackendLiveCapacity when desktop is busy, got %v", err)
	}

	// Step 5: Complete allocation -> Desktop cleanup frees the runner.
	_, _, err = service.Complete(context.Background(), alloc.ID, completionRequest{State: "completed"})
	if err != nil {
		t.Fatalf("complete allocation: %v", err)
	}

	capStatus, err = desktop.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop capacity after complete: %v", err)
	}
	if capStatus.ActiveRunners != 0 || backend.FreeSlots(capStatus) != 1 {
		t.Fatalf("expected 0 active 1 free after complete, got %+v", capStatus)
	}
}

func TestServiceWiresDesktopActiveCounter_RestartScenario(t *testing.T) {
	cfg := config.Default()
	for i := range cfg.Pools {
		for name, backendCfg := range cfg.Pools[i].Backends {
			backendCfg.Enabled = false
			cfg.Pools[i].Backends[name] = backendCfg
		}
		cfg.Pools[i].Backends[model.BackendDesktop] = model.BackendConfig{
			Enabled:    true,
			Healthy:    true,
			MaxRunners: 2,
		}
	}

	// 1. Initial service instance with its desktop backend
	desktop1 := desktopbackend.New(cfg)
	service1 := NewService(cfg, backend.NewRegistry(desktop1), nil)

	// Step 1: Desktop is online and has 0 active runners
	capStatus, err := desktop1.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop1 capacity: %v", err)
	}
	if capStatus.ActiveRunners != 0 || backend.FreeSlots(capStatus) != 2 {
		t.Fatalf("expected 0 active 2 free initially, got %+v", capStatus)
	}

	// Step 2: Allocate runner on desktop via service1
	pinned := model.BackendDesktop
	alloc, err := service1.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &pinned,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate desktop: %v", err)
	}

	// Step 3: Verify desktop1 reflects 1 active runner
	capStatus, err = desktop1.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop1 capacity after alloc: %v", err)
	}
	if capStatus.ActiveRunners != 1 || backend.FreeSlots(capStatus) != 1 {
		t.Fatalf("expected 1 active 1 free, got %+v", capStatus)
	}

	// Step 4: Simulate broker restart!
	// A new service instance starts with a fresh desktop backend instance (empty in-memory map)
	// attached to the existing shared durable store.
	desktop2 := desktopbackend.New(cfg)
	service2 := NewServiceWithStore(cfg, backend.NewRegistry(desktop2), nil, service1.Store())

	// Step 5: desktop2 must report ActiveRunners=1 from the authoritative store count,
	// NOT 0 (which would happen if it relied on empty in-memory state).
	capStatus, err = desktop2.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop2 capacity after restart: %v", err)
	}
	if capStatus.ActiveRunners != 1 || backend.FreeSlots(capStatus) != 1 {
		t.Fatalf("expected 1 active 1 free on restarted broker, got %+v", capStatus)
	}

	// Step 6: Complete allocation via restarted service -> frees capacity in store
	_, _, err = service2.Complete(context.Background(), alloc.ID, completionRequest{State: "completed"})
	if err != nil {
		t.Fatalf("complete allocation: %v", err)
	}

	capStatus, err = desktop2.Capacity(context.Background())
	if err != nil {
		t.Fatalf("desktop2 capacity after complete: %v", err)
	}
	if capStatus.ActiveRunners != 0 || backend.FreeSlots(capStatus) != 2 {
		t.Fatalf("expected 0 active 2 free after complete, got %+v", capStatus)
	}
}

func TestSweepExpiredDynamicRunnerUnregistered(t *testing.T) {
	observer := &recordingObserver{}
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = 5 * time.Minute
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
		),
		nil,
	)
	service.observer = observer
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	// At 4m, should not expire
	if swept := service.SweepExpired(now.Add(4 * time.Minute)); swept != 0 {
		t.Fatalf("expected 0 swept at 4m, got %d", swept)
	}

	// At 6m, registrationTimeout (5m) has elapsed without registration
	swept := service.SweepExpired(now.Add(6 * time.Minute))
	if swept != 1 {
		t.Fatalf("expected 1 swept at 6m, got %d", swept)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok {
		t.Fatal("allocation not found after sweep")
	}
	if updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got %s", updated.State)
	}
	if !strings.Contains(updated.Error, "runner never registered or claimed") {
		t.Fatalf("expected unregistered timeout error, got %q", updated.Error)
	}

	foundEvent := false
	for _, ev := range observer.expiredEvents {
		if ev == "full:arc:unregistered" {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected full:arc:unregistered in %v", observer.expiredEvents)
	}
}

func TestSweepExpiredDynamicRunnerRegisteredExpiresAtIdleTimeout(t *testing.T) {
	observer := &recordingObserver{}
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = 5 * time.Minute
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
		),
		nil,
	)
	service.observer = observer
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 20 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	// Register allocation at 2m. Registration alone is not a job claim.
	service.now = func() time.Time { return now.Add(2 * time.Minute) }
	registered, ok, err := service.Register(context.Background(), allocation.ID)
	if err != nil || !ok {
		t.Fatalf("register failed: ok=%v err=%v", ok, err)
	}
	if registered.RegisteredAt == nil {
		t.Fatal("expected RegisteredAt to be set")
	}

	// At 6m the 5m registrationTimeout has passed, but the runner has only
	// been idle for 4m of the default 10m idle TTL.
	service.now = func() time.Time { return now.Add(6 * time.Minute) }
	if swept := service.SweepExpired(now.Add(6 * time.Minute)); swept != 0 {
		t.Fatalf("expected 0 swept at 6m, got %d", swept)
	}

	// At 13m the runner has been registered without a job for 11m. Idle TTL
	// expires it before the 20m job timeout.
	service.now = func() time.Time { return now.Add(13 * time.Minute) }
	swept := service.SweepExpired(now.Add(13 * time.Minute))
	if swept != 1 {
		t.Fatalf("expected 1 swept at 13m, got %d", swept)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok || updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got ok=%v state=%s", ok, updated.State)
	}
	if !strings.Contains(updated.Error, "idle timeout") {
		t.Fatalf("expected idle timeout error, got %q", updated.Error)
	}
	foundEvent := false
	for _, ev := range observer.expiredEvents {
		if ev == "full:arc:idle" {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected full:arc:idle in %v", observer.expiredEvents)
	}
}

func TestSweepExpiredDynamicRunnerClaimedNotExpiredUntilJobTimeout(t *testing.T) {
	observer := &recordingObserver{}
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = 5 * time.Minute
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
		),
		nil,
	)
	service.observer = observer
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: 20 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	service.now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, ok, err := service.Register(context.Background(), allocation.ID); err != nil || !ok {
		t.Fatalf("register failed: ok=%v err=%v", ok, err)
	}
	if _, ok, err := service.Claim(context.Background(), allocation.ID); err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}

	// Past the default idle TTL, a claimed job is left alone.
	service.now = func() time.Time { return now.Add(13 * time.Minute) }
	if swept := service.SweepExpired(now.Add(13 * time.Minute)); swept != 0 {
		t.Fatalf("expected 0 swept at 13m for a claimed runner, got %d", swept)
	}

	service.now = func() time.Time { return now.Add(21 * time.Minute) }
	swept := service.SweepExpired(now.Add(21 * time.Minute))
	if swept != 1 {
		t.Fatalf("expected 1 swept at 21m, got %d", swept)
	}
	updated, ok := service.Get(allocation.ID)
	if !ok || updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got ok=%v state=%s", ok, updated.State)
	}
	foundEvent := false
	for _, ev := range observer.expiredEvents {
		if ev == "full:arc:job_timeout" {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected full:arc:job_timeout in %v", observer.expiredEvents)
	}
}

func TestSweepExpiredStaticRunnerUnclaimed(t *testing.T) {
	observer := &recordingObserver{}
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = 10 * time.Minute
	for i := range cfg.Pools {
		if cfg.Pools[i].Name == model.PoolLite {
			b := cfg.Pools[i].Backends[model.BackendAzureVM]
			b.Enabled = true
			b.RunnerLabel = "az-vm-static"
			cfg.Pools[i].Backends[model.BackendAzureVM] = b
		}
	}
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendAzureVM},
		),
		nil,
	)
	service.observer = observer
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }

	azurePin := model.BackendAzureVM
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &azurePin,
		JobTimeout: 60 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	if allocation.RegisteredAt == nil {
		t.Fatal("expected RegisteredAt to be automatically set for static runner")
	}
	if allocation.ClaimedAt != nil {
		t.Fatal("expected ClaimedAt to be nil initially")
	}

	// At 5m, should not expire
	if swept := service.SweepExpired(now.Add(5 * time.Minute)); swept != 0 {
		t.Fatalf("expected 0 swept at 5m, got %d", swept)
	}

	// At 11m, registrationTimeout (10m) has elapsed without job claiming
	swept := service.SweepExpired(now.Add(11 * time.Minute))
	if swept != 1 {
		t.Fatalf("expected 1 swept at 11m, got %d", swept)
	}

	updated, ok := service.Get(allocation.ID)
	if !ok || updated.State != model.StateExpired {
		t.Fatalf("expected expired state, got ok=%v state=%s", ok, updated.State)
	}
	if !strings.Contains(updated.Error, "static runner label never claimed") {
		t.Fatalf("expected unclaimed timeout error, got %q", updated.Error)
	}

	foundEvent := false
	for _, ev := range observer.expiredEvents {
		if ev == "lite:azure-vm:unclaimed" {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected lite:azure-vm:unclaimed in %v", observer.expiredEvents)
	}
}

func TestSweepExpiredStaticRunnerClaimedNotExpired(t *testing.T) {
	observer := &recordingObserver{}
	cfg := config.Default()
	cfg.Broker.RegistrationTimeout = 10 * time.Minute
	for i := range cfg.Pools {
		if cfg.Pools[i].Name == model.PoolLite {
			b := cfg.Pools[i].Backends[model.BackendAzureVM]
			b.Enabled = true
			b.RunnerLabel = "az-vm-static"
			cfg.Pools[i].Backends[model.BackendAzureVM] = b
		}
	}
	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendAzureVM},
		),
		nil,
	)
	service.observer = observer
	now := time.Unix(1000, 0)
	service.now = func() time.Time { return now }

	azurePin := model.BackendAzureVM
	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		Backend:    &azurePin,
		JobTimeout: 60 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}

	// Claim allocation at 3m
	service.now = func() time.Time { return now.Add(3 * time.Minute) }
	claimed, ok, err := service.Claim(context.Background(), allocation.ID)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}
	if claimed.ClaimedAt == nil {
		t.Fatal("expected ClaimedAt to be set")
	}

	// At 15m, registrationTimeout has elapsed but job was claimed -> must NOT expire!
	if swept := service.SweepExpired(now.Add(15 * time.Minute)); swept != 0 {
		t.Fatalf("expected 0 swept at 15m, got %d", swept)
	}
	updated, ok := service.Get(allocation.ID)
	if !ok || updated.State != model.StateReady {
		t.Fatalf("expected ready state, got ok=%v state=%s", ok, updated.State)
	}
}

func TestServiceCrossPoolBackendCapacityLimits(t *testing.T) {
	cfg := model.BrokerConfig{
		Broker: model.BrokerRuntimeConfig{
			DefaultPool: model.PoolName("pool-a"),
			BackendLimits: map[model.BackendName]int{
				model.BackendAzureVM: 2,
			},
		},
		Pools: []model.PoolConfig{
			{
				Name: "pool-a",
				Backends: map[model.BackendName]model.BackendConfig{
					model.BackendAzureVM: {
						Enabled:             true,
						Healthy:             true,
						Weight:              1,
						MaxRunners:          2,
						CrossPoolMaxRunners: 2,
						RunnerLabel:         "az-vm-a",
					},
				},
			},
			{
				Name: "pool-b",
				Backends: map[model.BackendName]model.BackendConfig{
					model.BackendAzureVM: {
						Enabled:             true,
						Healthy:             true,
						Weight:              1,
						MaxRunners:          2,
						CrossPoolMaxRunners: 2,
						RunnerLabel:         "az-vm-b",
					},
				},
			},
		},
	}

	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendAzureVM},
		),
		nil,
	)

	// Allocate 1 in pool-a -> succeeds
	allocA1, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       "pool-a",
		JobTimeout: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate pool-a #1 failed: %v", err)
	}

	// Allocate 1 in pool-b -> succeeds
	allocB1, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       "pool-b",
		JobTimeout: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate pool-b #1 failed: %v", err)
	}

	// Total active for azure-vm across pools is now 2 (which equals crossPoolMaxRunners=2).
	// Attempt to allocate another in pool-a -> must fail with scheduler.ErrNoCapacity!
	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       "pool-a",
		JobTimeout: 10 * time.Minute,
	})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected ErrNoCapacity, got %v", err)
	}

	// Also attempt in pool-b -> must fail with scheduler.ErrNoCapacity!
	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       "pool-b",
		JobTimeout: 10 * time.Minute,
	})
	if !errors.Is(err, scheduler.ErrNoCapacity) {
		t.Fatalf("expected ErrNoCapacity, got %v", err)
	}

	// Complete allocA1 in pool-a
	_, _, err = service.Complete(context.Background(), allocA1.ID, completionRequest{State: "completed"})
	if err != nil {
		t.Fatalf("complete failed: %v", err)
	}

	// Now active count is 1. Allocating in pool-b should succeed!
	allocB2, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       "pool-b",
		JobTimeout: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("allocate pool-b #2 failed: %v", err)
	}
	if allocB2.ID == "" {
		t.Fatal("expected non-empty allocation id")
	}

	_ = allocB1
}

func TestAllocatePrefersNamedLocalBackendWithoutARC(t *testing.T) {
	cfg := config.Default()
	local := model.BackendName("kubernetes-shared")
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		arcCfg := cfg.Pools[index].Backends[model.BackendARC]
		delete(cfg.Pools[index].Backends, model.BackendARC)
		arcCfg.MaxRunners = 4
		cfg.Pools[index].Backends[local] = arcCfg
		cloudCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		cloudCfg.Enabled = true
		cloudCfg.Healthy = true
		cloudCfg.MaxRunners = 4
		cfg.Pools[index].Backends[model.BackendCodeBuild] = cloudCfg
	}
	service := NewService(cfg, backend.NewRegistry(testBackend{name: local}, testBackend{name: model.BackendCodeBuild}), nil)
	var output strings.Builder
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	for i := 0; i < 4; i++ {
		allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolLite})
		if err != nil {
			t.Fatalf("allocate %d: %v", i, err)
		}
		if allocation.SelectedBackend != local {
			t.Fatalf("allocation %d selected %s, want %s", i, allocation.SelectedBackend, local)
		}
	}
	if strings.Contains(output.String(), "fallback_reason=not-configured") {
		t.Fatalf("logged not-configured ARC fallback for a pool without ARC: %s", output.String())
	}
}

type restartOccupancyTestBackend struct {
	capacityTestBackend
	count int
	err   error
}

func (b *restartOccupancyTestBackend) RestartOccupancy(context.Context) (int, error) {
	return b.count, b.err
}

func TestRestartCapacityGapUsesExactOccupancyWhenAvailable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		err   error
		want  int
	}{
		{"sibling pods only", 0, nil, 0},
		{"one actual orphan", 1, nil, 1},
		{"inventory unavailable", 0, errors.New("inventory unavailable"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Broker.StateStore = model.StateStoreConfig{Type: store.TypeMemory}
			for _, pool := range cfg.Pools {
				if pool.Name != model.PoolLite {
					continue
				}
				cfg := pool.Backends[model.BackendCodeBuild]
				cfg.Enabled, cfg.Healthy, cfg.MaxRunners = true, true, 3
				pool.Backends[model.BackendCodeBuild] = cfg
			}
			impl := &restartOccupancyTestBackend{
				capacityTestBackend: capacityTestBackend{
					testBackend: testBackend{name: model.BackendCodeBuild},
					status:      backend.CapacityStatus{MaxRunners: 3, ActiveRunners: 3},
				}, count: tc.count, err: tc.err,
			}
			svc := NewService(cfg, backend.NewRegistry(impl), nil)
			got := 0
			for _, allocation := range svc.store.List() {
				if allocation.Metadata[restartOrphanHoldMetadataKey] == restartOrphanHoldMetadataVal {
					got++
				}
			}
			if got != tc.want {
				t.Fatalf("restart holds = %d, want %d", got, tc.want)
			}
		})
	}
}
