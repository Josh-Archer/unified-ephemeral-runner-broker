package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/budget"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/capacity"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/quality"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/scheduler"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"

	"go.opentelemetry.io/otel/codes"
)

var ErrNoMatchingBackendRepository = errors.New("no backend serves the requested repository")
var ErrUnknownPool = errors.New("pool is not configured")
var ErrNoMatchingBackendCapabilities = errors.New("no backend matches the requested capabilities")
var ErrAllocationNotFound = errors.New("allocation not found")
var ErrAllocationAlreadyCompleted = errors.New("allocation already in terminal state")
var ErrAllocationCanceled = errors.New("allocation canceled")
var ErrInvalidCompletionState = errors.New("invalid completion state")
var ErrBackendTierBlocked = errors.New("backend tier policy blocked allocation")
var ErrBackendLiveCapacity = errors.New("backend live capacity exhausted")
var ErrBackendBudgetExceeded = errors.New("backend allocation budget exceeded")

const (
	defaultWarmTTL         = 15 * time.Minute
	launchModeCold         = "cold"
	launchModeWarm         = "warm"
	defaultARCPollInterval = 100 * time.Millisecond
)

// LifecycleNotifier delivers allocation lifecycle events (ready, terminal, and quarantine).
// Implementations must be safe for concurrent use and must not block callers
// on remote I/O (async delivery is expected).
type LifecycleNotifier interface {
	Notify(status model.AllocationStatus)
}

type Service struct {
	// draining is set on SIGTERM: no new provisioning starts, so a rollout
	// cannot interrupt a provision mid-flight. See BeginDrain.
	draining           atomic.Bool
	cfg                model.BrokerConfig
	registry           *backend.Registry
	scheds             *scheduler.Registry
	fairShare          *scheduler.PriorityFairShare
	store              store.Store
	observer           Observer
	lifecycle          LifecycleNotifier
	admission          *backendAdmission
	tierMgr            *tier.Manager
	freshPressureCheck func(context.Context, string) bool
	capacityMgr        *capacity.Manager
	budgets            *budget.Tracker
	quality            *quality.Tracker
	warmMu             sync.Mutex
	// workflowJobMu serializes webhook-driven allocation so one job id never
	// yields two allocations.
	workflowJobMu sync.Mutex
	jobRetries    workflowJobRetries
	regPenalties  registrationPenalties
	initErr       error
	health        func(context.Context) error
	now           func() time.Time
	// disabledPools are pools removed at startup because their config failed
	// validation. They are not in cfg.Pools. /healthz and metrics report them.
	disabledPools []DisabledPool
}

func NewService(cfg model.BrokerConfig, registry *backend.Registry, health func(context.Context) error) *Service {
	stateStore, storeErr := store.NewFromConfig(cfg.Broker.StateStore)
	if store.IsNil(stateStore) {
		// Never run on a typed-nil store (home#4206): fall back to memory and
		// surface the error through initErr and health instead of panicking.
		if storeErr == nil {
			storeErr = fmt.Errorf("state store %q returned a nil store", cfg.Broker.StateStore.Type)
		}
		stateStore = store.NewMemory()
	}
	return newServiceWithStore(cfg, registry, health, stateStore, storeErr)
}

// NewServiceWithStore builds a service against an injected store. Used by HA
// concurrency tests that share one store across simulated replicas.
func NewServiceWithStore(cfg model.BrokerConfig, registry *backend.Registry, health func(context.Context) error, stateStore store.Store) *Service {
	var storeErr error
	if store.IsNil(stateStore) {
		if stateStore != nil {
			storeErr = fmt.Errorf("state store is a typed nil %T", stateStore)
		}
		stateStore = store.NewMemory()
	}
	return newServiceWithStore(cfg, registry, health, stateStore, storeErr)
}

func newServiceWithStore(cfg model.BrokerConfig, registry *backend.Registry, health func(context.Context) error, stateStore store.Store, storeErr error) *Service {
	if health == nil {
		health = func(context.Context) error { return nil }
	}
	schedulerRegistry := scheduler.NewRegistry()
	baseHealth := health
	health = func(ctx context.Context) error {
		if err := baseHealth(ctx); err != nil {
			return err
		}
		if stateStore != nil {
			return stateStore.Ping(ctx)
		}
		return nil
	}
	admissionStore := store.AsAdmissionStateStore(stateStore)
	qualityCfg := cfg.Broker.QualityAware
	service := &Service{
		cfg:      cfg,
		registry: registry,
		scheds:   schedulerRegistry,
		// Share one PriorityFairShare instance with the scheduler registry so
		// fairShare.enabled and scheduler: priority-fair-share do not diverge.
		fairShare:   schedulerRegistry.PriorityFairShare(),
		store:       stateStore,
		observer:    noopObserver{},
		admission:   newBackendAdmission(admissionStore),
		tierMgr:     tier.NewManager(),
		capacityMgr: capacity.NewManager(),
		budgets:     budget.NewTracker(admissionStore),
		quality:     quality.NewTracker(qualityCfg.Window, qualityCfg.MinSamples),
		health:      health,
		now:         time.Now,
	}
	if registry != nil && stateStore != nil {
		for _, b := range registry.All() {
			if receiver, ok := b.(backend.ActiveCountReceiver); ok {
				receiver.SetActiveCounter(stateStore)
			}
		}
	}
	service.initErr = firstErr(
		storeErr,
		validateSchedulers(cfg.Pools, schedulerRegistry),
		service.rehydrateSchedulerState(),
		service.reconcileRestartOrphans(context.Background()),
	)
	return service
}

// Store returns the underlying allocation store (for HA leader wiring).
func (s *Service) Store() store.Store {
	if s == nil {
		return nil
	}
	return s.store
}

// SetFreshPressureCheck is configured before the service begins serving.
func (s *Service) SetFreshPressureCheck(check func(context.Context, string) bool) {
	s.freshPressureCheck = check
}

func (s *Service) SetTierManager(manager *tier.Manager) {
	s.tierMgr = manager
}

func (s *Service) SetCapacityManager(manager *capacity.Manager) {
	if manager == nil {
		manager = capacity.NewManager()
	}
	s.capacityMgr = manager
}

func (s *Service) CapacityManager() *capacity.Manager {
	return s.capacityMgr
}

// QualityTracker exposes rolling quality stats (tests and diagnostics).
func (s *Service) QualityTracker() *quality.Tracker {
	return s.quality
}

func (s *Service) SetObserver(observer Observer) {
	if observer == nil {
		s.observer = noopObserver{}
		return
	}
	s.observer = observer
}

func (s *Service) SetLifecycleNotifier(notifier LifecycleNotifier) {
	s.lifecycle = notifier
}

// markState updates allocation state and emits lifecycle webhooks for terminal
// and quarantine transitions. Ready is intentionally excluded because warm
// claim updates the record further before the final Save; callers must
// notifyReady after that.
func (s *Service) markState(id string, state model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	updated, ok := s.store.MarkState(id, state, now, message)
	if ok {
		s.notifyLifecycleTerminal(updated)
	}
	return updated, ok
}

func (s *Service) notifyReady(status model.AllocationStatus) {
	if status.State != model.StateReady {
		return
	}
	s.notifyLifecycle(status)
}

func (s *Service) notifyLifecycleTerminal(status model.AllocationStatus) {
	switch status.State {
	case model.StateFailed, model.StateExpired, model.StateCompleted, model.StateCanceled, model.StateQuarantined:
		s.notifyLifecycle(status)
	}
}

func (s *Service) notifyLifecycle(status model.AllocationStatus) {
	if s == nil || s.lifecycle == nil || status.ID == "" {
		return
	}
	s.lifecycle.Notify(status)
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) reaperGrace() time.Duration {
	if s == nil {
		return 0
	}
	grace := s.cfg.Broker.OrphanCleanup.GracePeriod
	if grace < 0 {
		return 0
	}
	return grace
}

func (s *Service) rehydrateSchedulerState() error {
	if s.store == nil {
		return nil
	}
	now := s.now()
	for _, status := range s.store.List() {
		if !isSchedulerAccountedState(status.State) {
			continue
		}
		pool, err := s.resolvePool(status.Pool)
		if err != nil {
			s.expireUnrehydratableAllocation(status, now, fmt.Sprintf("rehydrate skipped: %v", err))
			continue
		}
		selected := status.SelectedBackend
		if selected == "" {
			s.expireUnrehydratableAllocation(status, now, "rehydrate skipped: selected backend is empty")
			continue
		}
		if !status.ExpiresAt.IsZero() && !status.ExpiresAt.Add(s.reaperGrace()).After(now) {
			s.expireUnrehydratableAllocation(status, now, "rehydrate skipped: allocation expired")
			continue
		}
		const reason = "rehydrate skipped: registration timeout elapsed"
		if _, expired := s.expireRegistration(status, now, s.isStaticLabelBackend(status.Pool, selected), reason); expired {
			logRehydrateSkipped(status, reason)
			continue
		}
		request := model.AllocationRequest{
			Pool:          status.Pool,
			Backend:       &selected,
			Tenant:        status.Tenant,
			PriorityClass: status.PriorityClass,
		}
		// Rehydrate under hard maxRunners only: soft reserves must not expire
		// already-admitted lower-priority work after a restart.
		rehydratePool := pool
		if rehydratePool.FairShare.Enabled && len(rehydratePool.FairShare.SoftReserves) > 0 {
			rehydratePool.FairShare.SoftReserves = nil
		}
		if _, err := s.reserve(rehydratePool, request); err != nil {
			s.expireUnrehydratableAllocation(status, now, fmt.Sprintf("rehydrate skipped: %v", err))
			continue
		}
	}
	return nil
}

func (s *Service) expireUnrehydratableAllocation(status model.AllocationStatus, now time.Time, reason string) {
	if status.ID == "" || s.store == nil {
		return
	}
	nextState := model.StateExpired
	if status.State == model.StateWarm {
		nextState = model.StateFailed
	}
	_, _ = s.markState(status.ID, nextState, now, reason)
	logRehydrateSkipped(status, reason)
}

func logRehydrateSkipped(status model.AllocationStatus, reason string) {
	logAllocationEvent(context.Background(), "allocation_rehydrate_skipped", map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(status.SelectedBackend),
		"state":         string(status.State),
		"reason":        reason,
	})
}

const (
	restartOrphanHoldMetadataKey = "restart_orphan_hold"
	restartOrphanHoldMetadataVal = "true"
	orphanReasonMidAllocate      = "mid_allocate"
	orphanReasonCapacityGap      = "capacity_gap"
)

// reconcileRestartOrphans runs once at service construction after scheduler
// rehydration. It covers the process-local / non-HA failure mode where a
// restart forgets in-flight work or leaves incomplete reserved records:
//
//  1. Incomplete reserved allocations (empty runner label) are treated as
//     mid-allocate crashes: reconstruct a deterministic runner label when
//     possible, quarantine or expire them, release capacity, and best-effort
//     Cleanup so provider runners are not left forever.
//  2. For process-local stores, backends that publish Capacity() are probed.
//     When the provider reports more active/pending/warm runners than the
//     local store accounts for, synthetic reserved holds absorb the gap so
//     the broker does not over-admit while orphans drain, and metrics/alerts
//     surface the condition.
//
// Memory stores always lose allocation history on restart; this path cannot
// recover lost IDs, only detect capacity gaps and bound over-admission.
func (s *Service) reconcileRestartOrphans(ctx context.Context) error {
	if s == nil || s.store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.now()
	storeType := strings.ToLower(strings.TrimSpace(s.cfg.Broker.StateStore.Type))
	if storeType == "" {
		storeType = store.TypeMemory
	}

	if store.IsProcessLocal(storeType) {
		logAllocationEvent(ctx, "state_store_process_local_startup", map[string]string{
			"store":   storeType,
			"warning": "process-local state does not survive multi-replica failover; memory loses all in-flight allocations on restart",
		})
		if storeType == store.TypeMemory {
			s.observer.ObserveProcessLocalStateLoss(storeType)
			logAllocationEvent(ctx, "state_store_memory_restart", map[string]string{
				"store":  storeType,
				"effect": "in-flight allocations forgotten; cloud runners may be orphaned until provider timeout, finalize, or capacity-gap holds expire",
			})
		}
	}

	_ = s.terminalizeIncompleteReserved(ctx, now)

	if store.IsProcessLocal(storeType) {
		s.rebuildFromLiveRunners(ctx, now)
		s.reconcileProviderCapacityGaps(ctx, now)
	}

	s.observeState()
	return nil
}

func (s *Service) terminalizeIncompleteReserved(ctx context.Context, now time.Time) int {
	updated := 0
	for _, status := range s.store.List() {
		if status.State != model.StateReserved {
			continue
		}
		if strings.TrimSpace(status.RunnerLabel) != "" {
			// Reserved with a label is unusual but treat as known work; leave it
			// for the normal expiry path.
			continue
		}
		// Skip synthetic capacity holds created by this same reconcile pass.
		if status.Metadata[restartOrphanHoldMetadataKey] == restartOrphanHoldMetadataVal {
			continue
		}

		if strings.TrimSpace(status.RunnerLabel) == "" && status.SelectedBackend != "" && status.ID != "" {
			status.RunnerLabel = backend.DefaultRunnerLabel(status.SelectedBackend, status.ID)
		}

		nextState := model.StateExpired
		nextMessage := "restart reconcile: incomplete reserved allocation (mid-allocate)"
		nextExpiresAt := now
		if s.cfg.Broker.OrphanCleanup.Enabled {
			nextState = model.StateQuarantined
			nextMessage = "restart reconcile: incomplete reserved allocation quarantined"
			if s.cfg.Broker.OrphanCleanup.QuarantineTTL > 0 {
				nextExpiresAt = now.Add(s.cfg.Broker.OrphanCleanup.QuarantineTTL)
			}
		}

		// Persist reconstructed label before the state transition so Cleanup
		// receives the best available identity.
		if err := s.store.Save(status); err != nil {
			logAllocationEvent(ctx, "allocation_restart_reconcile_failed", map[string]string{
				"allocation_id": allocationIDLabel(status.ID),
				"pool":          string(status.Pool),
				"backend":       string(status.SelectedBackend),
				"error":         err.Error(),
			})
			continue
		}
		if _, ok := s.store.MarkState(status.ID, nextState, nextExpiresAt, nextMessage); !ok {
			continue
		}
		if pool, err := s.resolvePool(status.Pool); err == nil {
			// release frees scheduler capacity rehydrated earlier and best-effort
			// CleanupBackend.Cleanup for the reconstructed label.
			s.release(ctx, pool, status.SelectedBackend, status)
		}
		s.observer.ObserveRestartOrphans(status.SelectedBackend, orphanReasonMidAllocate, 1)
		logAllocationEvent(ctx, "allocation_restart_"+string(nextState), map[string]string{
			"allocation_id": allocationIDLabel(status.ID),
			"pool":          string(status.Pool),
			"backend":       string(status.SelectedBackend),
			"reason":        orphanReasonMidAllocate,
		})
		updated++
	}
	return updated
}

func (s *Service) reconcileProviderCapacityGaps(ctx context.Context, now time.Time) {
	if s.registry == nil {
		return
	}
	seen := map[model.BackendName]struct{}{}
	for _, pool := range s.cfg.Pools {
		for backendName, cfg := range pool.Backends {
			if !cfg.Enabled || !cfg.Healthy {
				continue
			}
			if _, ok := seen[backendName]; ok {
				continue
			}
			seen[backendName] = struct{}{}

			impl, ok := s.registry.Get(backendName)
			if !ok {
				continue
			}
			capacityBackend, ok := impl.(backend.CapacityBackend)
			if !ok {
				continue
			}

			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			var providerUsed int
			var err error
			if occupancy, ok := impl.(backend.RestartOccupancyBackend); ok {
				providerUsed, err = occupancy.RestartOccupancy(probeCtx)
			} else {
				var capStatus backend.CapacityStatus
				capStatus, err = capacityBackend.Capacity(probeCtx)
				providerUsed = capStatus.ActiveRunners + capStatus.PendingRunners + capStatus.WarmRunners
			}
			cancel()
			if err != nil {
				logAllocationEvent(ctx, "restart_capacity_probe_failed", map[string]string{
					"backend": string(backendName),
					"error":   err.Error(),
				})
				continue
			}

			if providerUsed < 0 {
				providerUsed = 0
			}
			localUsed := s.countLocalAccounted(backendName)
			gap := providerUsed - localUsed
			if gap <= 0 {
				continue
			}

			s.observer.ObserveRestartOrphans(backendName, orphanReasonCapacityGap, gap)
			created := s.createRestartOrphanHolds(pool, backendName, gap, now)
			logAllocationEvent(ctx, "restart_capacity_gap", map[string]string{
				"backend":       string(backendName),
				"provider_used": fmt.Sprintf("%d", providerUsed),
				"local_used":    fmt.Sprintf("%d", localUsed),
				"gap":           fmt.Sprintf("%d", gap),
				"holds_created": fmt.Sprintf("%d", created),
			})
		}
	}
}

const restoredFromProviderMetadataKey = "restored_from_provider"

// rebuildFromLiveRunners recreates ready allocations for provider runners
// (e.g. uecb-runner-* pods) that the local store no longer knows about, so a
// restart keeps their slots accounted and their completion webhooks and
// Cleanup still resolve. Runners without a verifiable allocation id are left
// to the capacity-gap holds.
func (s *Service) rebuildFromLiveRunners(ctx context.Context, now time.Time) int {
	if s.registry == nil {
		return 0
	}
	timeout := s.cfg.Broker.DefaultJobTimeout
	if timeout <= 0 {
		timeout = 60 * time.Minute
	}
	rebuilt := 0
	seen := map[model.BackendName]struct{}{}
	for _, pool := range s.cfg.Pools {
		for backendName, cfg := range pool.Backends {
			if !cfg.Enabled {
				continue
			}
			if _, ok := seen[backendName]; ok {
				continue
			}
			seen[backendName] = struct{}{}
			impl, ok := s.registry.Get(backendName)
			if !ok {
				continue
			}
			inventory, ok := impl.(backend.InventoryBackend)
			if !ok {
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			runners, err := inventory.LiveRunners(probeCtx)
			cancel()
			if err != nil {
				logAllocationEvent(ctx, "restart_inventory_failed", map[string]string{
					"backend": string(backendName),
					"error":   err.Error(),
				})
				continue
			}
			for _, runner := range runners {
				if _, exists := s.store.Get(runner.AllocationID); exists {
					continue
				}
				runnerPool, err := s.resolvePool(runner.Pool)
				if err != nil {
					continue
				}
				if _, ok := runnerPool.Backends[backendName]; !ok {
					continue
				}
				if s.rebuildLiveRunner(ctx, runnerPool, backendName, runner, now, timeout) {
					rebuilt++
				}
			}
		}
	}
	return rebuilt
}

func (s *Service) rebuildLiveRunner(ctx context.Context, pool model.PoolConfig, backendName model.BackendName, runner backend.LiveRunner, now time.Time, timeout time.Duration) bool {
	metadata := map[string]string{restoredFromProviderMetadataKey: "true"}
	for key, value := range runner.Metadata {
		metadata[key] = value
	}
	request := &model.AllocationRequest{
		Pool:             pool.Name,
		Backend:          backendNamePtr(backendName),
		TargetRepository: runner.Repository,
		WorkflowJobID:    runner.WorkflowJobID,
	}
	created := runner.CreatedAt
	if created.IsZero() {
		created = now
	}
	registered := created
	status := model.AllocationStatus{
		ID:              runner.AllocationID,
		Pool:            pool.Name,
		SelectedBackend: backendName,
		RunnerLabel:     backend.DefaultRunnerLabel(backendName, runner.AllocationID),
		Repository:      runner.Repository,
		CreatedAt:       created,
		RegisteredAt:    &registered,
		ExpiresAt:       now.Add(timeout),
		State:           model.StateReady,
		Error:           "rebuilt after restart from live provider runner",
		Metadata:        metadata,
		Request:         request,
	}
	if label := metadata["runner_label"]; label != "" {
		status.RunnerLabel = label
	}
	// An idle warm pod has no workflow job. Restore it as warm so the pool
	// returns to its ready count instead of treating the pod as a running job
	// and cold-starting another. A consumed runner carries a workflow job id
	// and stays ready.
	if runner.WorkflowJobID == 0 && strings.TrimSpace(runner.Metadata[backend.MetadataLaunchModeKey]) == launchModeWarm {
		cfg := pool.Backends[backendName]
		status.State = model.StateWarm
		status.ExpiresAt = now.Add(resolveWarmTTL(cfg))
		status.Error = "rebuilt warm runner after restart from live provider runner"
		if strings.TrimSpace(runner.Metadata["github_runner_id"]) == "" {
			status.RegisteredAt = nil
		}
	}
	// Account the slot. Without room, leave it to the capacity-gap holds.
	if _, err := s.reserve(pool, model.AllocationRequest{Pool: pool.Name, Backend: backendNamePtr(backendName)}); err != nil {
		logAllocationEvent(ctx, "restart_inventory_unaccounted", map[string]string{
			"allocation_id": allocationIDLabel(status.ID),
			"pool":          string(pool.Name),
			"backend":       string(backendName),
			"error":         err.Error(),
		})
		return false
	}
	if err := s.store.Save(status); err != nil {
		s.release(context.Background(), pool, backendName, status)
		return false
	}
	logAllocationEvent(ctx, "allocation_restart_rebuilt", map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(pool.Name),
		"backend":       string(backendName),
	})
	return true
}

func (s *Service) countLocalAccounted(backendName model.BackendName) int {
	count := 0
	for _, status := range s.store.List() {
		if status.SelectedBackend != backendName {
			continue
		}
		if isSchedulerAccountedState(status.State) {
			count++
		}
	}
	return count
}

// createRestartOrphanHolds reserves synthetic slots so a process-local restart
// that forgot allocation IDs does not immediately over-admit against provider
// runners that are still running. Holds expire with the default job timeout
// (or quarantine TTL when orphan cleanup is enabled) and are reaped by SweepExpired.
func (s *Service) createRestartOrphanHolds(pool model.PoolConfig, backendName model.BackendName, gap int, now time.Time) int {
	if gap <= 0 {
		return 0
	}
	timeout := s.cfg.Broker.DefaultJobTimeout
	if timeout <= 0 {
		timeout = 60 * time.Minute
	}
	created := 0
	for i := 0; i < gap; i++ {
		id := fmt.Sprintf("restart-orphan-%s-%d", backendName, i)
		if existing, exists := s.store.Get(id); exists {
			// Refresh expiry on repeated restarts with the same synthetic id.
			existing.ExpiresAt = now.Add(timeout)
			existing.Error = "restart orphan capacity hold refreshed"
			existing.State = model.StateReserved
			copyAllocationMetadata(&existing)
			existing.Metadata[restartOrphanHoldMetadataKey] = restartOrphanHoldMetadataVal
			_ = s.store.Save(existing)
			created++
			continue
		}

		hold := model.AllocationStatus{
			ID:              id,
			Pool:            pool.Name,
			SelectedBackend: backendName,
			Tenant:          "restart-orphan",
			State:           model.StateReserved,
			Error:           "capacity hold for provider runners detected after process restart (lost local allocation state)",
			ExpiresAt:       now.Add(timeout),
			Metadata: map[string]string{
				restartOrphanHoldMetadataKey: restartOrphanHoldMetadataVal,
			},
		}

		// Prefer reserving into the scheduler so over-admission is bounded.
		request := model.AllocationRequest{
			Pool:    pool.Name,
			Backend: &backendName,
			Tenant:  hold.Tenant,
		}
		if _, err := s.reserve(pool, request); err != nil {
			// No local scheduler room left; still record a quarantined marker for
			// observability when orphan cleanup is on.
			if s.cfg.Broker.OrphanCleanup.Enabled {
				hold.State = model.StateQuarantined
				hold.ExpiresAt = now
				if s.cfg.Broker.OrphanCleanup.QuarantineTTL > 0 {
					hold.ExpiresAt = now.Add(s.cfg.Broker.OrphanCleanup.QuarantineTTL)
				}
				_ = s.store.Save(hold)
				created++
			}
			continue
		}
		if err := s.store.Save(hold); err != nil {
			s.release(context.Background(), pool, backendName, hold)
			continue
		}
		created++
	}
	return created
}

func (s *Service) Allocate(ctx context.Context, request model.AllocationRequest) (model.AllocationStatus, error) {
	// Fast rejection before entering allocation or enqueueing.
	if pool, err := s.resolvePool(request.Pool); err == nil {
		if err := authorizeAPIWorkflowAdmission(ctx, pool, s.now()); err != nil {
			return model.AllocationStatus{}, err
		}
	}
	status, err := s.allocateNow(ctx, request, model.AllocationStatus{})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (s.initErr != nil && errors.Is(err, s.initErr)) {
			return status, err
		}
		pool, _ := s.resolvePool(request.Pool)
		return status, s.wrapAllocationError(pool, request, err)
	}
	return status, nil
}

// ErrDraining wraps scheduler.ErrNoCapacity so webhook demand that arrives
// during shutdown is persisted as pending and picked up by the next process,
// and API callers see a retryable capacity error.
var ErrDraining = fmt.Errorf("broker is draining for shutdown: %w", scheduler.ErrNoCapacity)

// BeginDrain stops new allocations, queue retries and warm-pool provisioning.
// In-flight provisions finish; the caller then shuts the HTTP server down.
func (s *Service) BeginDrain() { s.draining.Store(true) }

// Draining reports whether BeginDrain was called.
func (s *Service) Draining() bool { return s.draining.Load() }

func (s *Service) allocateNow(ctx context.Context, request model.AllocationRequest, existing model.AllocationStatus) (model.AllocationStatus, error) {
	if s.draining.Load() {
		return model.AllocationStatus{}, ErrDraining
	}
	started := s.now()
	resultPool := request.Pool
	var resultBackend model.BackendName
	launchMode := launchModeCold
	result := "failure"
	var allocationID string
	ctx, span := startSpan(ctx, spanAllocate,
		spanAttrPool(string(request.Pool)),
		spanAttrCorrelationID(correlationIDFromContext(ctx)),
	)
	defer func() {
		span.SetAttributes(
			spanAttrPool(string(resultPool)),
			spanAttrBackend(string(resultBackend)),
			spanAttrResult(result),
			spanAttrLaunchMode(launchMode),
		)
		if allocationID != "" {
			span.SetAttributes(spanAttrAllocationID(allocationID))
		}
		if result == "failure" {
			span.SetStatus(codes.Error, "allocation failed")
		}
		span.End()
		s.observer.ObserveAllocationResult(resultPool, resultBackend, result, s.now().Sub(started))
		s.observeState()
	}()

	if s.initErr != nil {
		return model.AllocationStatus{}, s.initErr
	}
	if err := s.health(ctx); err != nil {
		return model.AllocationStatus{}, err
	}

	pool, err := s.resolvePool(request.Pool)
	if err != nil {
		return model.AllocationStatus{}, err
	}
	resultPool = pool.Name
	if pool.WebhookWorkflowTrust != nil && !trustedWorkflowJobFromContext(ctx, pool.Name, request) {
		return model.AllocationStatus{}, errors.New("pool requires an admitted trusted webhook job")
	}
	// Recheck at the allocator boundary, including persisted pre-policy demand.
	if err := authorizeAPIWorkflowAdmission(ctx, pool, s.now()); err != nil {
		return model.AllocationStatus{}, err
	}
	// Size is a per-job request. Resolve it before the ARC snapshot so a class
	// that excludes ARC is treated as a pool that has no ARC lane.
	request, err = applySizeClass(s.cfg.Broker.SizeClasses, request)
	if err != nil {
		return model.AllocationStatus{}, err
	}
	pool, err = filterBackendsBySizeClass(pool, request, s.cfg.Broker.SizeClasses)
	if err != nil {
		return model.AllocationStatus{}, err
	}
	configuredARCCfg, arcWasConfigured := pool.Backends[model.BackendARC]

	explicitTimeout := request.JobTimeout > 0
	timeout := request.JobTimeout
	if timeout <= 0 {
		timeout = s.cfg.Broker.DefaultJobTimeout
	}
	request.JobTimeout = timeout

	// Match the target used during provisioning, including principal ownership
	// and saved ownership when a queued allocation is retried.
	target := existing
	target.Request = &request
	if claims, ok := principalFromContext(ctx); ok {
		applyPrincipal(&target, claims)
	}
	pool, err = filterBackendsByRepository(pool, request, target.TargetRepository())
	if err != nil {
		return model.AllocationStatus{}, err
	}

	pool, err = filterEligibleBackends(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}
	if explicitTimeout {
		pool, err = filterBackendsByTimeout(pool, request)
		if err != nil {
			if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
				result = "queued"
				return queued, nil
			}
			return model.AllocationStatus{}, err
		}
	}
	pinnedBackend := request.Backend
	var fallbackFromRateLimit bool
	pool, request, fallbackFromRateLimit, err = s.filterBackendsByAdmission(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}
	pool = s.filterRegistrationPenalized(pool, request)
	pool, err = s.filterFreshPressure(ctx, pool, request)
	if err != nil {
		return model.AllocationStatus{}, err
	}
	pool, err = s.filterBackendsByTierState(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}
	pool, err = s.filterBackendsByLiveCapacity(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}
	pool, err = s.filterBackendsByCapacityGroup(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}
	pool, err = s.filterBackendsByBudget(pool, request)
	if err != nil {
		if queued, ok := s.queueAllocation(ctx, request, resultPool, "", err, existing); ok {
			result = "queued"
			return queued, nil
		}
		return model.AllocationStatus{}, err
	}

	// Auto allocation requests prefer ARC. If it is full, briefly wait for
	// capacity to open before allowing the configured cloud backends to run.
	var selected model.BackendName
	reservePool := pool
	reserveRequest := request
	fallbackPool := pool
	var preReserved bool
	overflow := pool.EffectiveRoutingMode() == model.RoutingOverflow
	if alternatives := s.untriedLocalBackends(pool, request); overflow && len(alternatives.Backends) > 0 {
		candidate, reserveErr := s.reserve(alternatives, request)
		switch {
		case reserveErr == nil:
			selected, reservePool, fallbackPool, preReserved = candidate, alternatives, alternatives, true
			logAllocationEvent(ctx, "unschedulable_retry_alternate", map[string]string{
				"pool": string(pool.Name), "backend": string(selected),
				"job_id": fmt.Sprint(request.WorkflowJobID),
			})
		case !errors.Is(reserveErr, scheduler.ErrNoCapacity):
			return model.AllocationStatus{}, reserveErr
		}
	}
	if overflow && !preReserved && request.Backend == nil && hasFallbackBackend(pool) {
		arcCfg, arcConfigured := pool.Backends[model.BackendARC]
		localPool := localBackends(pool)
		if !arcConfigured && !arcWasConfigured && len(localPool.Backends) > 0 {
			// Pools whose in-cluster lane is not named "arc" (for example
			// kubernetes-shared) still prefer local capacity before cloud.
			candidate, reserveErr := s.reserve(localPool, request)
			switch {
			case reserveErr == nil:
				selected = candidate
				preReserved = true
			case errors.Is(reserveErr, scheduler.ErrNoCapacity):
				reservePool = fallbackBackends(pool)
				logAllocationEvent(ctx, "local_fallback", map[string]string{
					"pool":            string(pool.Name),
					"fallback_to":     "cloud",
					"fallback_reason": "saturated",
				})
			default:
				return model.AllocationStatus{}, reserveErr
			}
		} else if !arcConfigured || !arcCfg.Enabled || !arcCfg.Healthy || arcCfg.MaxRunners <= 0 {
			policyFiltered := false
			if !arcConfigured && arcWasConfigured {
				arcCfg, arcConfigured = configuredARCCfg, true
				// ARC is configured, enabled and healthy but was dropped by an
				// admission, tier, live-capacity or budget filter. That is not a
				// health failure, so report it separately.
				policyFiltered = configuredARCCfg.Enabled && configuredARCCfg.Healthy && configuredARCCfg.MaxRunners > 0
			}
			reason := arcUnavailableReason(arcCfg, arcConfigured)
			if policyFiltered {
				reason = "filtered-by-policy"
			}
			reservePool = fallbackBackends(pool)
			logARCFallback(ctx, pool.Name, reason, fallbackTarget(reservePool))
		} else {
			arcPool := pool
			arcPool.Backends = map[model.BackendName]model.BackendConfig{model.BackendARC: arcCfg}
			arcRequest := request
			arcRequest.Backend = backendNamePtr(model.BackendARC)
			wait, poll := arcFirstWaits(s.cfg.Broker.ARCFirst)
			deadline := time.Now().Add(wait)
			for {
				candidate, reserveErr := s.reserve(arcPool, arcRequest)
				if reserveErr == nil {
					selected = candidate
					reservePool, reserveRequest, preReserved = arcPool, arcRequest, true
					break
				}
				if !errors.Is(reserveErr, scheduler.ErrNoCapacity) {
					return model.AllocationStatus{}, reserveErr
				}
				if wait <= 0 || !time.Now().Before(deadline) {
					reservePool = fallbackBackends(fallbackPool)
					logARCFallback(ctx, pool.Name, "saturated", fallbackTarget(fallbackBackends(fallbackPool)))
					break
				}
				delay := poll
				if remaining := time.Until(deadline); remaining < delay {
					delay = remaining
				}
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return model.AllocationStatus{}, ctx.Err()
				case <-timer.C:
				}
			}
		}
	}

	// Preserve warm starts among the selected lane. ARC remains preferred even
	// when a cloud backend currently has a warm allocation.
	var warmPreference model.BackendName
	if overflow && request.Backend == nil && !preReserved {
		warmPool := reservePool
		if locals := localBackends(reservePool); len(locals.Backends) > 0 {
			warmPool = locals
		}
		if preferred, ok := s.preferredWarmBackend(warmPool); ok {
			warmPreference = preferred
			reserveRequest.Backend = &warmPreference
		}
	}

	// Outer loop retries selection when a provider rejects reservation due to
	// live capacity exhaustion. Local scheduler reservations remain the broker
	// concurrency authority; provider rejection is the final capacity check.
	var rateLimitedFallback model.BackendName
	var capacityFallback model.BackendName
	for {
		for {
			if preReserved {
				preReserved = false
				err = nil
			} else {
				selected, err = s.reserve(reservePool, reserveRequest)
			}
			if warmPreference != "" {
				preferred := warmPreference
				// A warm preference applies only to this selection attempt. It is
				// not a caller pin and must never be persisted on queued demand.
				warmPreference = ""
				reserveRequest.Backend = nil
				if errors.Is(err, scheduler.ErrNoCapacity) {
					if !isCloudFallback(preferred) && fallbackTarget(reservePool) == "cloud" {
						// Retry unpinned so available local capacity still wins.
						continue
					}
					if alternatives := localReservationFallback(reservePool, preferred); len(alternatives.Backends) > 0 {
						reservePool = alternatives
						continue
					}
				}
			}
			if err != nil {
				if errors.Is(err, scheduler.ErrNoCapacity) {
					if capacityFallback != "" {
						return model.AllocationStatus{}, fmt.Errorf("selected backend %q capacity exhausted and no fallback backend is available: %w", capacityFallback, ErrBackendLiveCapacity)
					}
					if rateLimitedFallback != "" {
						return model.AllocationStatus{}, fmt.Errorf("selected backend %q is rate-limited and no fallback backend is available: %w", rateLimitedFallback, ErrBackendRateLimited)
					}
					if fallbackFromRateLimit && pinnedBackend != nil {
						return model.AllocationStatus{}, fmt.Errorf("pinned backend %q is rate-limited and no fallback backend is available: %w", *pinnedBackend, ErrBackendRateLimited)
					}
				}
				if queued, ok := s.queueAllocation(ctx, reserveRequest, reservePool.Name, "", err, existing); ok {
					result = "queued"
					return queued, nil
				}
				return model.AllocationStatus{}, err
			}
			if s.admission == nil {
				pool = reservePool
				request = reserveRequest
				break
			}
			decision := s.admission.allow(reservePool.Name, selected, reservePool.Backends[selected], s.now(), false, true)
			if !decision.Allowed {
				s.release(context.Background(), reservePool, selected, model.AllocationStatus{Pool: reservePool.Name, SelectedBackend: selected})
				s.observer.ObserveBackendAdmissionRejected(reservePool.Name, selected, decision.Reason)
				switch decision.Reason {
				case "circuit-open":
					if overflow && selected == model.BackendARC && pinnedBackend == nil && hasFallbackBackend(fallbackPool) {
						logARCFallback(ctx, pool.Name, "circuit-open", fallbackTarget(fallbackBackends(fallbackPool)))
						reservePool = fallbackBackends(fallbackPool)
						reserveRequest.Backend = nil
						continue
					}
					if !overflow && pinnedBackend == nil {
						reservePool = withoutBackend(reservePool, selected)
						if len(reservePool.Backends) > 0 {
							continue
						}
					}
					err := fmt.Errorf("selected backend %q is not admissible: %w", selected, ErrBackendCircuitOpen)
					if queued, ok := s.queueAllocation(ctx, reserveRequest, reservePool.Name, selected, err, existing); ok {
						result = "queued"
						return queued, nil
					}
					return model.AllocationStatus{}, err
				case "rate-limited":
					rateLimitedFallback = selected
					if overflow && selected == model.BackendARC && pinnedBackend == nil && hasFallbackBackend(fallbackPool) {
						logARCFallback(ctx, pool.Name, "rate-limited", fallbackTarget(fallbackBackends(fallbackPool)))
						reservePool = fallbackBackends(fallbackPool)
					} else {
						reservePool = withoutBackend(reservePool, selected)
					}
					reserveRequest.Backend = nil
					if len(reservePool.Backends) > 0 {
						continue
					}
					err := fmt.Errorf("selected backend %q is rate-limited and no fallback backend is available: %w", selected, ErrBackendRateLimited)
					return model.AllocationStatus{}, err
				default:
					err := fmt.Errorf("selected backend %q is not admissible: %s", selected, decision.Reason)
					if queued, ok := s.queueAllocation(ctx, reserveRequest, reservePool.Name, selected, err, existing); ok {
						result = "queued"
						return queued, nil
					}
					return model.AllocationStatus{}, err
				}
			}
			pool = reservePool
			request = reserveRequest
			break
		}
		resultBackend = selected
		s.observer.ObserveAllocationStart(pool.Name)
		logAllocationEvent(ctx, "allocation_admitted", map[string]string{
			"pool":    string(pool.Name),
			"backend": string(selected),
		})

		allocation := s.prepareAllocation(ctx, request, existing, pool.Name, selected, timeout)
		retryReservation := allocation
		if request.WorkflowJobID > 0 && existing.State == model.StatePending && !existing.ExpiresAt.IsZero() {
			// Acquiring a runner starts its execution lease. If acquisition
			// fails and returns to demand, keep the original queue deadline.
			retryReservation.ExpiresAt = existing.ExpiresAt
		}
		allocationID = allocation.ID

		if err := s.saveReservedAllocation(allocation, pool); err != nil {
			s.release(context.Background(), pool, selected, allocation)
			if errors.Is(err, store.ErrNoCapacity) {
				if pinnedBackend == nil {
					// The scheduler's snapshot can miss cross-pool or tenant
					// occupancy. Try an already-eligible local peer, never a
					// cloud backend or a bypass of the transactional limit.
					if alternatives := localReservationFallback(reservePool, selected); len(alternatives.Backends) > 0 {
						reservePool = alternatives
						reserveRequest.Backend = nil
						continue
					}
				}
				if queued, ok := s.queueAllocation(ctx, request, pool.Name, selected, scheduler.ErrNoCapacity, existing); ok {
					result = "queued"
					return queued, nil
				}
				return model.AllocationStatus{}, scheduler.ErrNoCapacity
			}
			return model.AllocationStatus{}, err
		}

		backendImpl, ok := s.registry.Get(selected)
		if !ok {
			s.release(context.Background(), pool, selected, allocation)
			s.markState(allocation.ID, model.StateFailed, s.now(), "backend not registered")
			return model.AllocationStatus{}, fmt.Errorf("backend implementation missing: %s", selected)
		}

		if warmAllocation, ok := s.consumeWarmAllocation(ctx, pool, selected, allocation); ok {
			if pool.FairShare.Enabled && s.fairShare != nil {
				// The cold reservation already passed quota and capacity checks for
				// the consuming tenant, so it becomes the consumer's hold on the warm
				// runner. Only the prewarm reservation (held under the warm runner's
				// own "default" tenant) is released. Releasing and re-reserving here
				// opened a window where a concurrent request could take the slot,
				// letting the handoff bypass quota and leak the "default" hold.
				s.fairShare.Release(pool.Name, selected, warmAllocation)
				s.cleanupAllocation(ctx, allocation)
			} else {
				// Drop the cold reservation; warm capacity remains held by the
				// prewarm reservation created earlier.
				s.release(ctx, pool, selected, allocation)
			}
			if err := s.store.Delete(allocation.ID); err != nil {
				return model.AllocationStatus{}, err
			}
			launchMode = launchModeWarm
			nowWarm := s.now()
			warmAllocation, saved, err := s.store.UpdateAllocation(warmAllocation.ID, func(current *model.AllocationStatus) bool {
				if current.State != model.StateReady {
					return false
				}
				current.CorrelationID = allocation.CorrelationID
				current.Tenant = request.Tenant
				current.PriorityClass = request.PriorityClass
				current.RequestedLabels = append([]string(nil), request.Labels...)
				current.ExpiresAt = allocation.ExpiresAt
				current.CreatedAt = nowWarm
				current.ReadyAt = &nowWarm
				current.RegisteredAt = &nowWarm
				current.Subject = allocation.Subject
				current.Repository = allocation.Repository
				current.Owner = allocation.Owner
				current.Metadata = annotateSizeClass(s.cfg.Broker.SizeClasses, withLaunchModeMetadata(
					backend.WithCapabilitiesMetadata(pool.Backends[selected], current.Metadata),
					launchMode,
				), request.Labels)
				return true
			})
			if err != nil {
				return model.AllocationStatus{}, err
			}
			if !saved {
				return warmAllocation, ErrAllocationCanceled
			}
			s.recordBudgetUsage(pool, selected)
			s.recordEstimatedCost(pool, selected)
			launchLatency := time.Duration(0)
			s.observer.ObserveLaunchLatency(pool.Name, selected, launchMode, launchLatency)
			s.observer.ObserveRegistrationLatency(pool.Name, selected, launchLatency)
			s.recordQualitySuccess(pool.Name, selected, launchLatency)
			result = "success"
			allocation = warmAllocation
			allocationID = allocation.ID
			logAllocationEvent(ctx, "allocation_ready", map[string]string{
				"allocation_id": allocation.ID,
				"pool":          string(pool.Name),
				"backend":       string(selected),
				"launch_mode":   launchMode,
			})
			return allocation, nil
		}

		if err := authorizeAPIWorkflowAdmission(ctx, pool, s.now()); err != nil {
			s.release(ctx, pool, selected, allocation)
			s.markState(allocation.ID, model.StateFailed, s.now(), err.Error())
			return model.AllocationStatus{}, err
		}
		launchStarted := s.now()
		provisionCtx, provisionSpan := startSpan(ctx, spanBackendProvision,
			spanAttrPool(string(pool.Name)),
			spanAttrBackend(string(selected)),
			spanAttrAllocationID(allocation.ID),
			spanAttrLaunchMode(launchMode),
			spanAttrCorrelationID(correlationIDFromContext(ctx)),
		)
		provisioned, err := backendImpl.Provision(provisionCtx, request, allocation)
		launchLatency := s.now().Sub(launchStarted)
		s.observer.ObserveLaunchLatency(pool.Name, selected, launchMode, launchLatency)
		s.observer.ObserveRegistrationLatency(pool.Name, selected, launchLatency)
		if err != nil {
			endSpan(provisionSpan, err)
			jitDeferred := errors.Is(err, github.ErrJITRegistrationDeferred)
			if !jitDeferred {
				s.recordBackendFailure(pool, selected, err, s.now())
				s.recordQualityFailure(pool.Name, selected, backend.IsCapacityExhausted(err))
			}
			// Cancel may have already released capacity and marked the allocation
			// terminal while provision was in flight. Only release/fail when the
			// reservation is still ours.
			if current, canceled := s.allocationCanceledDuringProvision(allocation.ID); canceled {
				return current, ErrAllocationCanceled
			}
			abandoned, abandonedOK := s.abandonReservedAllocation(context.Background(), pool, allocation, model.StateFailed, err.Error())
			if !abandonedOK {
				if abandoned.State == model.StateCanceled {
					return abandoned, ErrAllocationCanceled
				}
				if isTerminalAllocationState(abandoned.State) {
					return abandoned, err
				}
			}
			if jitDeferred {
				// No external registration was attempted. Keep the ordinary
				// reservation release above, but do not fall back or penalize
				// a healthy backend for an exhausted polling deadline.
				return model.AllocationStatus{}, err
			}
			if backend.IsCapacityExhausted(err) {
				capacityFallback = selected
				s.observer.ObserveLiveCapacityDecision(pool.Name, selected, "provider-reject", 0)
				logAllocationEvent(ctx, "allocation_capacity_reject", map[string]string{
					"allocation_id": allocation.ID,
					"pool":          string(pool.Name),
					"backend":       string(selected),
					"error":         err.Error(),
				})
				if overflow && selected == model.BackendARC && pinnedBackend == nil && hasFallbackBackend(fallbackPool) {
					logARCFallback(ctx, pool.Name, "provider-capacity-rejected", fallbackTarget(fallbackBackends(fallbackPool)))
				}
				if pinnedBackend != nil && *pinnedBackend == selected && !fallbackFromRateLimit {
					// Pinned requests are not silently rerouted on live-capacity rejection.
					if existing.ID == "" {
						_ = s.store.Delete(allocation.ID)
					}
					return model.AllocationStatus{}, fmt.Errorf("pinned backend %q live capacity exhausted: %w", selected, ErrBackendLiveCapacity)
				}
				if overflow && selected == model.BackendARC && pinnedBackend == nil {
					reservePool = fallbackBackends(fallbackPool)
				} else {
					reservePool = withoutBackend(reservePool, selected)
				}
				reserveRequest.Backend = nil
				if existing.ID == "" {
					_ = s.store.Delete(allocation.ID)
					existing = model.AllocationStatus{}
				} else {
					existing = retryReservation
					existing.State = model.StatePending
					existing.Error = err.Error()
				}
				if len(reservePool.Backends) > 0 {
					continue
				}
				return model.AllocationStatus{}, fmt.Errorf("selected backend %q capacity exhausted and no fallback backend is available: %w", selected, ErrBackendLiveCapacity)
			}
			arcFallbackPool := reservePool
			if overflow {
				arcFallbackPool = fallbackPool
			}
			if selected == model.BackendARC && pinnedBackend == nil && isARCUnavailableFailure(err) && hasFallbackBackend(arcFallbackPool) {
				reservePool = fallbackBackends(arcFallbackPool)
				if overflow {
					logARCFallback(ctx, pool.Name, arcFailureReason(err), fallbackTarget(reservePool))
				}
				reserveRequest.Backend = nil
				if existing.ID == "" {
					_ = s.store.Delete(allocation.ID)
					existing = model.AllocationStatus{}
				} else {
					existing = retryReservation
					existing.State = model.StatePending
					existing.Error = err.Error()
				}
				if len(reservePool.Backends) > 0 {
					continue
				}
			}
			if queued, ok := s.queueAllocation(ctx, request, pool.Name, selected, err, retryReservation); ok {
				result = "queued"
				return queued, nil
			}
			if !abandonedOK && abandoned.ID != "" {
				// Reservation was taken by cancel/expire; surface that outcome.
				return abandoned, err
			}
			logAllocationEvent(ctx, "allocation_failed", map[string]string{
				"allocation_id": allocation.ID,
				"pool":          string(pool.Name),
				"backend":       string(selected),
				"error":         err.Error(),
			})
			return model.AllocationStatus{}, err
		}
		provisionSpan.SetAttributes(spanAttrResult("success"))
		endSpan(provisionSpan, nil)

		allocation.RunnerLabel = provisioned.RunnerLabel
		allocation.Metadata = annotateSizeClass(s.cfg.Broker.SizeClasses, withLaunchModeMetadata(
			backend.WithCapabilitiesMetadata(pool.Backends[selected], provisioned.Metadata),
			launchMode,
		), request.Labels)
		readyAt := s.now()
		isStatic := s.isStaticLabelBackend(pool.Name, selected)
		// A runner may register or claim while Provision is still returning.
		// Commit the launch against the latest reservation.
		ready, saved, saveErr := s.store.UpdateAllocation(allocation.ID, func(current *model.AllocationStatus) bool {
			if current.State != model.StateReserved {
				return false
			}
			current.RunnerLabel = allocation.RunnerLabel
			copyAllocationMetadata(current)
			maps.Copy(current.Metadata, allocation.Metadata)
			current.State = model.StateReady
			current.ReadyAt = &readyAt
			if isStatic && !current.IsRegistered() {
				current.RegisteredAt = &readyAt
			}
			return true
		})
		if saveErr != nil {
			s.release(context.Background(), pool, selected, allocation)
			s.cleanupAllocation(context.Background(), allocation)
			return model.AllocationStatus{}, saveErr
		}
		if !saved {
			return s.finalizeCanceledDuringProvision(ctx, allocation)
		}
		allocation = ready
		s.notifyReady(allocation)
		s.recordBackendSuccess(pool, selected, s.now())
		s.recordBudgetUsage(pool, selected)
		s.recordEstimatedCost(pool, selected)
		s.recordQualitySuccess(pool.Name, selected, launchLatency)
		result = "success"
		allocationID = allocation.ID
		logAllocationEvent(ctx, "allocation_ready", map[string]string{
			"allocation_id": allocation.ID,
			"pool":          string(pool.Name),
			"backend":       string(selected),
			"launch_mode":   launchMode,
		})

		return allocation, nil
	}
}

func (s *Service) prepareAllocation(ctx context.Context, request model.AllocationRequest, existing model.AllocationStatus, pool model.PoolName, selected model.BackendName, timeout time.Duration) model.AllocationStatus {
	allocation := existing
	if allocation.ID == "" {
		allocation.ID = newID()
		allocation.CorrelationID = correlationIDFromContext(ctx)
		allocation.Attempts = 0
		allocation.CreatedAt = s.now()
	} else if allocation.CreatedAt.IsZero() {
		allocation.CreatedAt = s.now()
	}
	allocation.Pool = pool
	allocation.SelectedBackend = selected
	allocation.Tenant = request.Tenant
	allocation.PriorityClass = request.PriorityClass
	allocation.RequestedLabels = append([]string(nil), request.Labels...)
	allocation.Metadata = map[string]string{backend.MetadataLaunchModeKey: launchModeCold}
	if request.WorkflowJobID == 0 || existing.ID == "" || existing.State == model.StatePending || allocation.ExpiresAt.IsZero() {
		// The pending deadline bounds acquisition, not the acquired runner.
		// Start one fixed job lease on reservation; do not renew at claim.
		allocation.ExpiresAt = s.now().Add(timeout)
	}
	allocation.RetryAfter = time.Time{}
	allocation.State = model.StateReserved
	allocation.Error = ""
	requestCopy := request
	allocation.Request = &requestCopy
	if claims, ok := principalFromContext(ctx); ok {
		applyPrincipal(&allocation, claims)
	}
	return allocation
}

// saveReservedAllocation persists a newly reserved/warm allocation under
// transactional capacity limits so concurrent replicas cannot over-admit.
// When fair-share soft reserves are configured, lower-priority lanes see a
// reduced maxRunners so higher-lane slots remain free under shared capacity.
func (s *Service) saveReservedAllocation(allocation model.AllocationStatus, pool model.PoolConfig) error {
	maxRunners := 0
	if cfg, ok := pool.Backends[allocation.SelectedBackend]; ok {
		maxRunners = cfg.MaxRunners
	}
	tenantQuota := 0
	if pool.FairShare.Enabled {
		maxRunners = scheduler.EffectiveMaxRunners(maxRunners, pool.FairShare, allocation.PriorityClass)
		tenant := strings.TrimSpace(allocation.Tenant)
		if tenant == "" {
			tenant = "default"
		}
		if quota, ok := pool.FairShare.Quota(tenant); ok {
			tenantQuota = quota
		}
	}
	backendLimit := 0
	if cfg, ok := pool.Backends[allocation.SelectedBackend]; ok {
		backendLimit = cfg.CrossPoolMaxRunners
	}
	if limit, ok := s.cfg.Broker.BackendLimits[allocation.SelectedBackend]; ok && limit > 0 {
		if backendLimit == 0 || limit < backendLimit {
			backendLimit = limit
		}
	}
	if limit := s.pressureRunnerLimit(allocation.SelectedBackend); limit > 0 && (backendLimit == 0 || limit < backendLimit) {
		backendLimit = limit
	}
	group := model.ResolveCapacityGroup(s.cfg, allocation.SelectedBackend)
	return s.store.SaveWithCapacityLimits(allocation, store.CapacityLimits{
		Fleet:       s.cfg.Broker.MaxConcurrentRunners,
		PoolBackend: maxRunners, Tenant: tenantQuota, Backend: backendLimit,
		GroupMembers: group.Members, Group: group.Cap,
	})
}

func (s *Service) queueAllocation(ctx context.Context, request model.AllocationRequest, pool model.PoolName, selected model.BackendName, cause error, existing model.AllocationStatus) (model.AllocationStatus, bool) {
	if pool == "" {
		pool = request.Pool
	}
	if configured, err := s.resolvePool(pool); err == nil && (configured.WebhookWorkflowTrust != nil || configured.APIWorkflowAdmission != nil) {
		// A retry must acquire a fresh admission through its original entry point.
		return model.AllocationStatus{}, false
	}
	capacityWait := workflowCapacityError(request, cause)
	if !s.queueEnabled() || (!queueableError(cause) && !capacityWait) {
		return model.AllocationStatus{}, false
	}
	if existing.ID != "" && existing.Attempts >= normalizeQueueMaxAttempts(s.cfg.Broker.Queue) && !capacityWait {
		return model.AllocationStatus{}, false
	}

	now := s.now()
	timeout := request.JobTimeout
	if timeout <= 0 {
		timeout = s.cfg.Broker.DefaultJobTimeout
	}
	status := existing
	if status.ID == "" {
		status.ID = newID()
		status.CorrelationID = correlationIDFromContext(ctx)
		status.ExpiresAt = now.Add(timeout)
	}
	// A capacity wait has to record when it started. Hosted overflow ignores a
	// zero CreatedAt so a missing timestamp cannot look infinitely old, which
	// would also hide this pending allocation from the saturateAfter check.
	if status.CreatedAt.IsZero() && capacityWait {
		status.CreatedAt = now
	}
	status.Pool = pool
	status.SelectedBackend = selected
	status.Tenant = request.Tenant
	status.PriorityClass = request.PriorityClass
	status.RequestedLabels = append([]string(nil), request.Labels...)
	status.RetryAfter = now.Add(normalizeQueueRetryAfter(s.cfg.Broker.Queue))
	status.State = model.StatePending
	status.Error = cause.Error()
	requestCopy := request
	requestCopy.JobTimeout = timeout
	status.Request = &requestCopy
	copyAllocationMetadata(&status)
	status.Metadata["queue_reason"] = queueReason(cause)
	if claims, ok := principalFromContext(ctx); ok {
		applyPrincipal(&status, claims)
	}
	_ = s.store.Save(status)
	fields := map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(status.SelectedBackend),
		"reason":        status.Metadata["queue_reason"],
	}
	if cause != nil {
		// The reason is only a category; the cause names the gate that refused.
		fields["cause"] = cause.Error()
	}
	if status.Metadata["queue_reason"] == "no-capacity" {
		fields["capacity_caps"] = s.noCapacityCaps(pool)
	}
	var tierBlock *tierPolicyBlockError
	if errors.As(cause, &tierBlock) {
		if caps := tierBlock.capacityCaps(); caps != "" {
			fields["capacity_caps"] = caps
		}
	}
	logAllocationEvent(ctx, "allocation_pending", fields)
	return status, true
}

// noCapacityCaps names, per backend of the pool, the limit that stops a new
// allocation: "maxRunners" (pool cap), "crossPoolMaxRunners" (cap shared by
// every pool on the backend), "pressure-auto-off" (a tier rule disabled it),
// "disabled", "scheduler-reserved" (the scheduler's in-memory reservations
// fill maxRunners even though the store shows room), or "free" when it passed
// these static checks. "free" does not cover admission circuits, rate limits,
// or routing preferences, so the cause field is the authority on why an
// allocation is pending. Counts are active/cap. The
// result is sorted so log lines are stable, e.g.
// "arc=crossPoolMaxRunners(10/10),kubernetes-desktop=pressure-auto-off".
func (s *Service) noCapacityCaps(poolName model.PoolName) string {
	pool, err := s.resolvePool(poolName)
	if err != nil {
		return "unknown-pool"
	}
	names := make([]string, 0, len(pool.Backends))
	for name := range pool.Backends {
		names = append(names, string(name))
	}
	fleetLimit := s.cfg.Broker.MaxConcurrentRunners
	fleetUsed := 0
	if fleetLimit > 0 {
		var err error
		fleetUsed, err = s.store.CountFleetActive()
		if err != nil {
			return "fleet-capacity-unavailable"
		}
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, raw := range names {
		name := model.BackendName(raw)
		cfg := pool.Backends[name]
		active := s.store.CountActive(pool.Name, name)
		shared := s.store.CountBackendActive(name)
		group := model.ResolveCapacityGroup(s.cfg, name)
		groupUsed := 0
		if group.Cap > 0 {
			groupUsed = s.capacityGroupOccupancy(group.Members)
		}
		pressureLimit := s.pressureRunnerLimit(name)
		reserved := s.backendActiveCount(pool, name)
		var limit string
		switch {
		case !cfg.Enabled || !cfg.Healthy:
			limit = "disabled"
		case fleetLimit > 0 && fleetUsed >= fleetLimit:
			limit = fmt.Sprintf("maxConcurrentRunners(%d/%d)", fleetUsed, fleetLimit)
		case pressureLimit > 0 && shared >= pressureLimit:
			limit = fmt.Sprintf("pressureLimit(%d/%d)", shared, pressureLimit)
		case cfg.CrossPoolMaxRunners > 0 && shared >= cfg.CrossPoolMaxRunners:
			limit = fmt.Sprintf("crossPoolMaxRunners(%d/%d)", shared, cfg.CrossPoolMaxRunners)
		case active >= cfg.MaxRunners:
			limit = fmt.Sprintf("maxRunners(%d/%d)", active, cfg.MaxRunners)
		case group.Cap > 0 && groupUsed >= group.Cap:
			limit = fmt.Sprintf("capacityGroup(%d/%d)", groupUsed, group.Cap)
		case s.cfg.Broker.TierRouting.Enabled && s.tierMgr != nil && !s.pinnedBackendAllowedByTier(pool.Name, name):
			limit = s.tierBlockDetail(pool.Name, name)
		case s.liveCapacityLimit(name, cfg, active) != "":
			limit = s.liveCapacityLimit(name, cfg, active)
		case s.registrationPenalized(pool.Name, name, s.now()):
			limit = "registration-penalized"
		case reserved >= cfg.MaxRunners:
			// The store can lag the scheduler's in-memory reservations; a
			// backend the scheduler already counts as full is not free.
			limit = fmt.Sprintf("scheduler-reserved(%d/%d)", reserved, cfg.MaxRunners)
		default:
			limit = fmt.Sprintf("free(%d/%d)", active, cfg.MaxRunners)
		}
		parts = append(parts, raw+"="+limit)
	}
	return strings.Join(parts, ",")
}

func (s *Service) ReconcileQueue(ctx context.Context, now time.Time) int {
	if !s.queueEnabled() || s.draining.Load() {
		return 0
	}
	updated := 0
	for _, status := range s.store.List() {
		if status.State == model.StatePending {
			updated += s.reconcileQueuedAllocation(ctx, status, now)
		}
	}
	s.observeState()
	return updated
}

func (s *Service) reconcileQueuedAllocation(ctx context.Context, status model.AllocationStatus, now time.Time) int {
	if status.Request != nil && status.Request.WorkflowJobID > 0 {
		// Cancellation and shared-label execution binding use the same lock.
		// Re-read after taking it so a stale queue snapshot cannot resurrect demand.
		s.workflowJobMu.Lock()
		defer s.workflowJobMu.Unlock()
		var ok bool
		status, ok = s.store.Get(status.ID)
		if !ok {
			return 0
		}
	}
	if status.State != model.StatePending || (!status.RetryAfter.IsZero() && status.RetryAfter.After(now)) {
		return 0
	}
	if status.Request == nil {
		s.markState(status.ID, model.StateFailed, now, "pending allocation is missing original request")
		return 1
	}
	if status.ExpiresAt.Before(now) {
		s.markState(status.ID, model.StateExpired, now, "pending allocation expired")
		return 1
	}
	capacityWait := waitingForWorkflowCapacity(status)
	if !capacityWait && status.Attempts >= normalizeQueueMaxAttempts(s.cfg.Broker.Queue) {
		s.markState(status.ID, model.StateFailed, now, "pending allocation retry attempts exhausted")
		return 1
	}
	// Occupied slots are normal for a workflow backlog, not failed launches.
	// Keep its deadline while preserving retry limits for actual backend failures.
	if !capacityWait {
		status.Attempts++
	}
	status.RetryAfter = now.Add(normalizeQueueRetryAfter(s.cfg.Broker.Queue))
	_ = s.store.Save(status)
	if _, err := s.allocateNow(ctx, *status.Request, status); err != nil {
		if _, ok := s.queueAllocation(ctx, *status.Request, status.Pool, status.SelectedBackend, err, status); !ok {
			s.markState(status.ID, model.StateFailed, now, err.Error())
		}
	}
	return 1
}

func (s *Service) ReconcileWarmPools() {
	if s.draining.Load() {
		return
	}
	s.warmMu.Lock()
	defer s.warmMu.Unlock()

	now := s.now()
	statuses := s.store.List()
	for _, pool := range s.cfg.Pools {
		s.reconcileWarmForPool(pool, statuses, now)
	}
}

func (s *Service) Health(ctx context.Context) error {
	if s.initErr != nil {
		return s.initErr
	}
	return s.health(ctx)
}

func (s *Service) Get(id string) (model.AllocationStatus, bool) {
	return s.store.Get(id)
}

func (s *Service) Cancel(ctx context.Context, id string) (model.AllocationStatus, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := s.now()
	result := "not_found"
	var poolName model.PoolName
	var backendName model.BackendName
	ctx, span := startSpan(ctx, spanCancel,
		spanAttrAllocationID(id),
		spanAttrCorrelationID(correlationIDFromContext(ctx)),
	)
	defer func() {
		span.SetAttributes(
			spanAttrPool(string(poolName)),
			spanAttrBackend(string(backendName)),
			spanAttrResult(result),
		)
		if result == "not_found" {
			span.SetStatus(codes.Error, "allocation not found")
		}
		span.End()
		s.observer.ObserveCancellation(poolName, backendName, result, s.now().Sub(started))
	}()

	// Cancel is idempotent: concurrent cancels and races with provision completion
	// converge on a single terminal canceled record and one capacity release.
	for {
		status, ok := s.store.Get(id)
		if !ok {
			return model.AllocationStatus{}, false
		}
		poolName = status.Pool
		backendName = status.SelectedBackend
		span.SetAttributes(
			spanAttrPool(string(status.Pool)),
			spanAttrBackend(string(status.SelectedBackend)),
			spanAttrState(string(status.State)),
			spanAttrCorrelationID(firstNonEmpty(status.CorrelationID, correlationIDFromContext(ctx))),
		)
		if isTerminalAllocationState(status.State) {
			result = "already_terminal"
			return status, true
		}
		updated, ok := s.store.CompareAndMarkState(id, status.State, model.StateCanceled, s.now(), "")
		if !ok {
			// Lost a race with provision ready/complete/expire; retry for idempotency.
			continue
		}
		s.notifyLifecycleTerminal(updated)
		if pool, err := s.resolvePool(updated.Pool); err == nil {
			s.release(ctx, pool, updated.SelectedBackend, updated)
		}
		result = "success"
		logAllocationEvent(ctx, "allocation_canceled", map[string]string{
			"allocation_id": allocationIDLabel(updated.ID),
			"pool":          string(updated.Pool),
			"backend":       string(updated.SelectedBackend),
			"state":         string(updated.State),
		})
		s.observeState()
		return updated, true
	}
}

type completionRequest struct {
	State        string `json:"state"`
	Error        string `json:"error"`
	Reason       string `json:"reason"`
	FailureClass string `json:"failure_class"`
}

func (s *Service) Complete(ctx context.Context, id string, request completionRequest) (model.AllocationStatus, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	started := s.now()
	result := "not_found"
	var poolName model.PoolName
	var backendName model.BackendName
	var completeErr error
	ctx, span := startSpan(ctx, spanFinalize,
		spanAttrAllocationID(id),
		spanAttrCorrelationID(correlationIDFromContext(ctx)),
	)
	defer func() {
		span.SetAttributes(
			spanAttrPool(string(poolName)),
			spanAttrBackend(string(backendName)),
			spanAttrResult(result),
		)
		endSpan(span, completeErr)
		s.observer.ObserveFinalization(poolName, backendName, result, s.now().Sub(started))
	}()

	status, ok := s.store.Get(id)
	if !ok {
		return model.AllocationStatus{}, false, nil
	}
	poolName = status.Pool
	backendName = status.SelectedBackend
	span.SetAttributes(
		spanAttrPool(string(status.Pool)),
		spanAttrBackend(string(status.SelectedBackend)),
		spanAttrState(string(status.State)),
		spanAttrCorrelationID(firstNonEmpty(status.CorrelationID, correlationIDFromContext(ctx))),
	)

	targetState, message, err := parseCompletionState(request)
	if err != nil {
		result = "error"
		completeErr = err
		return model.AllocationStatus{}, false, err
	}
	if strings.TrimSpace(message) == "" {
		message = defaultCompletionMessage(targetState)
	}
	if isTerminalAllocationState(status.State) {
		if status.State == targetState {
			result = string(targetState)
			return status, true, nil
		}
		result = "already_terminal"
		completeErr = fmt.Errorf("%w: current=%s requested=%s", ErrAllocationAlreadyCompleted, status.State, targetState)
		return status, true, completeErr
	}
	if status.State == targetState {
		result = string(targetState)
		return status, true, nil
	}

	updated, ok := s.markState(id, targetState, s.now(), message)
	if !ok {
		result = "conflict"
		return model.AllocationStatus{}, false, nil
	}
	if targetState == model.StateExpired {
		reason := request.Reason
		if reason == "" {
			reason = "client_expired"
		}
		s.observer.ObserveAllocationExpired(status.Pool, status.SelectedBackend, reason)
	}
	if isActiveAllocationState(status.State) {
		if pool, err := s.resolvePool(status.Pool); err == nil {
			s.release(ctx, pool, status.SelectedBackend, status)
			if targetState == model.StateFailed {
				s.recordBackendFailureClass(pool, status.SelectedBackend, request.FailureClass, s.now())
			}
		}
	}
	result = string(targetState)
	span.SetAttributes(spanAttrState(string(targetState)))
	logAllocationEvent(ctx, completionEventName(targetState), map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(status.SelectedBackend),
		"state":         string(targetState),
		"error":         message,
	})
	s.observeState()
	return updated, true, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// expiryRunnerEvidence describes what the broker observed, not whether the
// provider actually started a runner. Static labels are marked registered
// during allocation and are not a registration signal.
func expiryRunnerEvidence(status model.AllocationStatus, staticLabel bool) string {
	if status.ClaimedAt != nil && !status.ClaimedAt.IsZero() {
		return "claimed"
	}
	if staticLabel {
		return "static_label_unclaimed"
	}
	if status.RegisteredAt != nil && !status.RegisteredAt.IsZero() {
		return "registered_unclaimed"
	}
	return "no_registration_or_claim"
}

func (s *Service) SweepExpired(now time.Time) int {
	updated := 0
	grace := s.reaperGrace()
	statuses := s.store.List()
	activities := s.loadIdleActivity(context.Background(), statuses)
	for _, status := range statuses {
		if isActiveAllocationState(status.State) {
			if s.sweepRegistrationExpiry(status, now) {
				updated++
				continue
			}

			// Idle TTL: a registered ephemeral runner that never took a job
			// (or whose job was taken or cancelled) is deregistered, deleted,
			// and dropped from maxRunners / crossPoolMaxRunners. Claimed work
			// waits for job timeout. Warm runners are not in this loop.
			if s.expireIdleAllocation(status, now, activities[status.SelectedBackend]) {
				updated++
				continue
			}

			// 2. Past job-timeout TTL without finalize (+ optional grace):
			// Reap only after job_timeout (expires_at) plus optional grace.
			if status.ExpiresAt.IsZero() || status.ExpiresAt.Add(grace).After(now) {
				continue
			}

			// Past job-timeout TTL without finalize: treat as stale runner label
			// garbage (hard kill, cancelled workflow, or missing cleanup job).
			nextState := model.StateExpired
			nextMessage := "stale runner label reclaimed: allocation expired without finalize"
			nextExpiresAt := now
			orphanAction := orphanActionExpired
			if s.cfg.Broker.OrphanCleanup.Enabled {
				nextState = model.StateQuarantined
				nextMessage = "stale runner label quarantined: allocation past job timeout without finalize"
				nextExpiresAt = now
				orphanAction = orphanActionQuarantined
				if s.cfg.Broker.OrphanCleanup.QuarantineTTL > 0 {
					nextExpiresAt = now.Add(s.cfg.Broker.OrphanCleanup.QuarantineTTL)
				}
			}
			if expired, ok := s.store.CompareAndMarkState(status.ID, status.State, nextState, nextExpiresAt, nextMessage); ok {
				status = expired
				s.notifyLifecycleTerminal(status)
				if pool, err := s.resolvePool(status.Pool); err == nil {
					s.releaseStaleLabel(context.Background(), pool, status.SelectedBackend, status)
					if status.ReadyAt == nil || now.Sub(*status.ReadyAt) >= minimumRegistrationFailureAge {
						s.recordBackendFailureClass(pool, status.SelectedBackend, backend.FailureReasonWaitTimeout, now)
					}
				} else {
					// Still attempt provider cleanup when the pool config vanished.
					s.reclaimStaleRunnerLabel(context.Background(), status)
				}
				s.observer.ObserveOrphanCleanup(status.Pool, status.SelectedBackend, orphanAction)
				s.observer.ObserveAllocationReaped(status.Pool, status.SelectedBackend, string(nextState))
				if nextState == model.StateExpired {
					s.observer.ObserveAllocationExpired(status.Pool, status.SelectedBackend, "job_timeout")
				}
				logAllocationEvent(context.Background(), "allocation_reaped", map[string]string{
					"allocation_id": allocationIDLabel(status.ID),
					"pool":          string(status.Pool),
					"backend":       string(status.SelectedBackend),
					"state":         string(nextState),
				})
				logAllocationEvent(context.Background(), "allocation_"+string(nextState), map[string]string{
					"allocation_id":   allocationIDLabel(status.ID),
					"pool":            string(status.Pool),
					"backend":         string(status.SelectedBackend),
					"runner_label":    strings.TrimSpace(status.RunnerLabel),
					"reason":          "stale_label_without_finalize",
					"runner_evidence": expiryRunnerEvidence(status, s.isStaticLabelBackend(status.Pool, status.SelectedBackend)),
				})
				updated++
			}
			continue
		}

		if status.State != model.StateQuarantined {
			continue
		}

		if status.ExpiresAt.After(now) {
			continue
		}
		if _, ok := s.markState(status.ID, model.StateExpired, now, "stale runner label quarantine expired"); ok {
			// Retry provider cleanup in case the quarantine transition failed to
			// tear down the runner registration.
			s.reclaimStaleRunnerLabel(context.Background(), status)
			s.observer.ObserveOrphanCleanup(status.Pool, status.SelectedBackend, orphanActionQuarantineExpired)
			s.observer.ObserveAllocationExpired(status.Pool, status.SelectedBackend, "quarantine_ttl_elapsed")
			logAllocationEvent(context.Background(), "allocation_expired", map[string]string{
				"allocation_id": allocationIDLabel(status.ID),
				"pool":          string(status.Pool),
				"backend":       string(status.SelectedBackend),
				"runner_label":  strings.TrimSpace(status.RunnerLabel),
				"reason":        "quarantine_ttl_elapsed",
			})
			updated++
		}
	}
	if pruned, err := s.pruneFinishedAllocations(now); err != nil {
		log.Printf("prune finished allocations: %v", err)
	} else {
		updated += pruned
	}
	s.observeState()
	return updated
}

// pruneFinishedAllocations drops terminal allocation records older than the
// configured stateStore.retention window so file-backed state stays bounded.
func (s *Service) pruneFinishedAllocations(now time.Time) (int, error) {
	retention := store.EffectiveRetention(s.cfg.Broker.StateStore)
	if retention <= 0 {
		return 0, nil
	}
	n, err := s.store.PruneTerminal(now, retention)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		log.Printf("pruned %d finished allocations older than %s", n, retention)
	}
	return n, nil
}

func (s *Service) ReconcileBackendHealth() {
	if s.admission == nil {
		return
	}
	now := s.now()
	for _, pool := range s.cfg.Pools {
		for backendName, cfg := range pool.Backends {
			if !cfg.Enabled || !cfg.Healthy || !s.admission.probeDue(pool.Name, backendName, cfg, now) {
				continue
			}
			backendImpl, ok := s.registry.Get(backendName)
			if !ok {
				continue
			}
			probe, ok := backendImpl.(backendProbe)
			if !ok {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), normalizeProbeTimeout(cfg.CircuitBreaker))
			err := probe.Probe(ctx, pool, cfg)
			cancel()
			if err != nil {
				s.admission.deferProbe(pool.Name, backendName, cfg.CircuitBreaker, now, backend.FailureReasonProbeFailed)
				s.observer.ObserveBackendProbe(pool.Name, backendName, "failure")
				logAllocationEvent(context.Background(), "backend_probe_failed", map[string]string{
					"pool":    string(pool.Name),
					"backend": string(backendName),
					"error":   err.Error(),
				})
				continue
			}
			s.observer.ObserveBackendProbe(pool.Name, backendName, "success")
			s.recordBackendProbeSuccess(pool, backendName, now)
		}
	}
	s.observeCircuitState()
}

func (s *Service) observeState() {
	statuses := s.store.List()
	s.observer.ObserveActiveAllocations(statuses)
	s.observer.ObserveIdleRunners(idleRunnerSnapshots(statuses, s.now()))
	s.observer.ObserveCapacity(s.cfg, statuses)
	s.observer.ObserveBackendCosts(backendCostSnapshots(s.cfg))
	s.observer.ObserveStaleRunnerLabels(staleRunnerLabelSnapshots(statuses, s.now()))
	s.observeCircuitState()
	s.observeTierState()
	s.observeLiveCapacityState()
}

func backendCostSnapshots(cfg model.BrokerConfig) []backendCostSnapshot {
	out := make([]backendCostSnapshot, 0)
	for _, pool := range cfg.Pools {
		names := make([]model.BackendName, 0, len(pool.Backends))
		for name := range pool.Backends {
			names = append(names, name)
		}
		sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
		for _, name := range names {
			backendCfg := pool.Backends[name]
			out = append(out, backendCostSnapshot{
				Pool:      pool.Name,
				Backend:   name,
				CostClass: float64(budget.CostClass(name, backendCfg)),
				UnitCost:  budget.EstimatedUnitCost(name, backendCfg),
			})
		}
	}
	return out
}

func (s *Service) recordEstimatedCost(pool model.PoolConfig, backendName model.BackendName) {
	cfg, ok := pool.Backends[backendName]
	if !ok {
		cfg = model.BackendConfig{}
	}
	s.observer.ObserveEstimatedCost(pool.Name, backendName, budget.EstimatedUnitCost(backendName, cfg))
}

// staleRunnerLabelSnapshots reports allocations that still hold a runner label
// past the job-timeout TTL (overdue for sweep) or while quarantined.
func staleRunnerLabelSnapshots(statuses []model.AllocationStatus, now time.Time) []staleRunnerLabelSnapshot {
	type key struct {
		pool    model.PoolName
		backend model.BackendName
		phase   string
	}
	counts := map[key]int{}
	for _, status := range statuses {
		if strings.TrimSpace(status.RunnerLabel) == "" {
			continue
		}
		switch {
		case isActiveAllocationState(status.State) && !status.ExpiresAt.IsZero() && !status.ExpiresAt.After(now):
			counts[key{status.Pool, status.SelectedBackend, stalePhaseOverdue}]++
		case status.State == model.StateQuarantined:
			counts[key{status.Pool, status.SelectedBackend, stalePhaseQuarantined}]++
		}
	}
	if len(counts) == 0 {
		return nil
	}
	out := make([]staleRunnerLabelSnapshot, 0, len(counts))
	for k, n := range counts {
		out = append(out, staleRunnerLabelSnapshot{
			Pool:    k.pool,
			Backend: k.backend,
			Phase:   k.phase,
			Count:   n,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pool != out[j].Pool {
			return out[i].Pool < out[j].Pool
		}
		if out[i].Backend != out[j].Backend {
			return out[i].Backend < out[j].Backend
		}
		return out[i].Phase < out[j].Phase
	})
	return out
}

func (s *Service) observeLiveCapacityState() {
	if s.capacityMgr == nil || !s.cfg.Broker.LiveCapacity.Enabled {
		return
	}
	raw := s.capacityMgr.Snapshot()
	snapshots := make([]liveCapacitySnapshot, 0, len(raw))
	for _, snap := range raw {
		free := backend.FreeSlots(snap.Status)
		snapshots = append(snapshots, liveCapacitySnapshot{
			Backend: snap.Backend,
			Free:    free,
			Max:     snap.Status.MaxRunners,
			Stale:   snap.Stale,
			Source:  snap.Source,
			Err:     snap.Err != "",
		})
	}
	s.observer.ObserveLiveCapacityState(snapshots)
}

func (s *Service) observeCircuitState() {
	if s.admission == nil {
		return
	}
	s.observer.ObserveBackendCircuitState(s.admission.stateSnapshot(s.cfg))
}

func (s *Service) observeTierState() {
	if s.tierMgr == nil {
		return
	}
	decisions := s.tierMgr.Snapshot()
	snapshots := make([]tierDecisionSnapshot, 0, len(decisions))
	for _, decision := range decisions {
		snapshots = append(snapshots, tierDecisionSnapshot{
			Pool:    decision.Pool,
			Backend: decision.Backend,
			State:   decision.State,
			Stale:   decision.Stale,
			Rules:   decision.Rules,
		})
	}
	s.observer.ObserveTierState(snapshots)
}

// warmRunnerServes reports whether a warm runner can take request. Under owner
// scope warm runners register on the default repository, so they only serve
// allocations that resolve to that same repository.
func (s *Service) warmRunnerServes(request model.AllocationStatus) bool {
	scope := s.cfg.GitHub.Scope
	if !scope.IsPerRepository() {
		return true
	}
	warmScope, err := scope.ForRepository("")
	if err != nil {
		return false
	}
	wanted, err := scope.ForRepository(request.TargetRepository())
	if err != nil {
		return false
	}
	return strings.EqualFold(wanted.Repository, warmScope.Repository)
}

func (s *Service) consumeWarmAllocation(ctx context.Context, pool model.PoolConfig, backendName model.BackendName, request model.AllocationStatus) (model.AllocationStatus, bool) {
	cfg, ok := pool.Backends[backendName]
	if !ok || !cfg.Enabled || !cfg.Healthy || !isWarmProvisionableBackend(backendName, cfg) {
		return model.AllocationStatus{}, false
	}
	if !s.warmRunnerServes(request) {
		return model.AllocationStatus{}, false
	}

	s.warmMu.Lock()
	defer s.warmMu.Unlock()

	ttl := resolveWarmTTL(cfg)
	now := s.now()
	warm := filterWarmAllocations(s.store.List(), pool.Name, backendName)
	if len(warm) == 0 {
		return model.AllocationStatus{}, false
	}

	sortWarmByExpiration(warm)
	for _, candidate := range warm {
		if isWarmExpired(candidate, now, ttl) {
			s.recycleWarmAllocation(ctx, pool, candidate, "warm allocation expired")
			continue
		}
		if !warmCandidateServesSize(request.RequestedLabels, candidate.RequestedLabels) {
			continue
		}
		// Claim under warmMu before returning so concurrent consumers cannot
		// observe the same StateWarm runner. filterWarmAllocations only returns
		// StateWarm, so MarkState→ready removes it from the warm set atomically
		// with respect to other consumeWarmAllocation callers.
		current, ok := s.store.Get(candidate.ID)
		if !ok || current.State != model.StateWarm {
			continue
		}
		claimed, ok := s.store.MarkState(candidate.ID, model.StateReady, now, "")
		if !ok || claimed.State != model.StateReady {
			continue
		}
		return claimed, true
	}

	return model.AllocationStatus{}, false
}

func (s *Service) recycleWarmAllocation(ctx context.Context, pool model.PoolConfig, status model.AllocationStatus, reason string) {
	updated, ok := s.markState(status.ID, model.StateFailed, s.now(), reason)
	if !ok {
		return
	}
	s.release(ctx, pool, status.SelectedBackend, updated)
}

func (s *Service) reconcileWarmForPool(pool model.PoolConfig, statuses []model.AllocationStatus, now time.Time) {
	for backendName, cfg := range pool.Backends {
		if !isWarmProvisionableBackend(backendName, cfg) {
			continue
		}
		s.reconcileWarmForBackend(pool, backendName, cfg, statuses, now)
	}
}

func (s *Service) reconcileWarmForBackend(pool model.PoolConfig, backendName model.BackendName, cfg model.BackendConfig, statuses []model.AllocationStatus, now time.Time) {
	warmMin, warmMax, err := effectiveWarmBounds(cfg, now)
	if err != nil {
		logAllocationEvent(context.Background(), "warm_schedule_invalid", map[string]string{
			"pool":    string(pool.Name),
			"backend": string(backendName),
			"error":   err.Error(),
		})
		// Fail closed on schedule parse errors: do not grow the pool; still recycle TTL.
		warmMin, warmMax = 0, 0
	}
	ttl := resolveWarmTTL(cfg)

	warm := filterWarmAllocations(statuses, pool.Name, backendName)

	if !cfg.Enabled || !cfg.Healthy || cfg.MaxRunners <= 0 {
		for _, warmStatus := range warm {
			s.recycleWarmAllocation(context.Background(), pool, warmStatus, "warm backend disabled or unhealthy")
		}
		return
	}

	if warmMax <= 0 {
		for _, warmStatus := range warm {
			s.recycleWarmAllocation(context.Background(), pool, warmStatus, "warm disabled")
		}
		return
	}
	if s.backendTierBlockedForWarm(pool.Name, backendName) {
		for _, warmStatus := range warm {
			s.recycleWarmAllocation(context.Background(), pool, warmStatus, "warm backend blocked by tier policy")
		}
		return
	}

	sortWarmByExpiration(warm)
	for _, status := range warm {
		if isWarmExpired(status, now, ttl) {
			s.recycleWarmAllocation(context.Background(), pool, status, "warm allocation expired")
		}
	}

	warm = filterFreshWarm(s.store.List(), pool.Name, backendName, now, ttl)
	if len(warm) > warmMax {
		excess := len(warm) - warmMax
		for _, status := range warm[len(warm)-excess:] {
			s.recycleWarmAllocation(context.Background(), pool, status, "warm pool at max capacity")
		}
		warm = warm[:warmMax]
	}

	// A warm runner can already be taking a job in GitHub. Preserve its
	// normal lifetime and reserve future pressure-limited slots for demand.
	if s.pressureRunnerLimit(backendName) > 0 {
		return
	}

	target := normalizeWarmTarget(warmMin, warmMax, cfg.MaxRunners)
	// Cap warm refill by live Capacity()/free_slots so pre-warm never intentionally
	// overruns provider-reported headroom when live capacity routing is enabled.
	if remaining, ok := s.warmLiveCapacityHeadroom(pool, backendName, cfg); ok {
		if remaining <= 0 {
			return
		}
		if len(warm)+remaining < target {
			target = len(warm) + remaining
		}
	}
	for len(warm) < target {
		if err := s.createWarmAllocation(pool, backendName, now); err != nil {
			return
		}
		warm = append(warm, model.AllocationStatus{})
	}
}

// preferredWarmBackend picks a deterministic eligible backend that currently
// holds at least one non-expired warm allocation. Used for auto selection so
// warm capacity is consumed before cold launch when multiple backends are open.
func (s *Service) preferredWarmBackend(pool model.PoolConfig) (model.BackendName, bool) {
	now := s.now()
	statuses := s.store.List()
	var candidates []model.BackendName
	for name, cfg := range pool.Backends {
		if !cfg.Enabled || !cfg.Healthy || !isWarmProvisionableBackend(name, cfg) {
			continue
		}
		ttl := resolveWarmTTL(cfg)
		if len(filterFreshWarm(statuses, pool.Name, name, now, ttl)) == 0 {
			continue
		}
		candidates = append(candidates, name)
	}
	if len(candidates) == 0 {
		return "", false
	}
	sort.Slice(candidates, func(i, j int) bool {
		return string(candidates[i]) < string(candidates[j])
	})
	return candidates[0], true
}

// warmLiveCapacityHeadroom returns remaining provider free slots for warm refill.
// ok is false when live capacity is disabled or should not constrain warm growth
// (missing snapshot under pass-through).
func (s *Service) warmLiveCapacityHeadroom(pool model.PoolConfig, backendName model.BackendName, cfg model.BackendConfig) (int, bool) {
	if !s.cfg.Broker.LiveCapacity.Enabled || s.capacityMgr == nil {
		return 0, false
	}
	active := s.backendActiveCount(pool, backendName)
	snap, hasSnap := s.capacityMgr.Get(backendName)
	if !hasSnap {
		// Mirror allocation routing: missing data does not block under pass-through.
		return 0, false
	}
	effectiveMax, available, _ := capacity.EffectiveMaxRunners(cfg.MaxRunners, active, snap, true, s.cfg.Broker.LiveCapacity.FailureMode)
	if !available {
		return 0, true
	}
	remaining := effectiveMax - active
	if remaining < 0 {
		remaining = 0
	}
	// Also respect free_slots from the snapshot when present and healthy.
	if !snap.Stale && snap.Err == "" && snap.Source != "error" {
		free := backend.FreeSlots(snap.Status)
		if free < remaining {
			remaining = free
		}
	}
	return remaining, true
}

func (s *Service) createWarmAllocation(pool model.PoolConfig, backendName model.BackendName, now time.Time) error {
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return fmt.Errorf("backend %q is not configured for pool %q", backendName, pool.Name)
	}
	if err := s.validateWarmBackend(pool, backendName); err != nil {
		return err
	}
	if remaining, constrained := s.warmLiveCapacityHeadroom(pool, backendName, cfg); constrained && remaining <= 0 {
		return fmt.Errorf("warm backend %q has no live capacity headroom", backendName)
	}
	if s.admission != nil {
		decision := s.admission.allow(pool.Name, backendName, cfg, now, false, true)
		if !decision.Allowed {
			return fmt.Errorf("warm backend %q is not admissible: %s", backendName, decision.Reason)
		}
	}
	if s.pressureRunnerLimit(backendName) > 0 {
		return fmt.Errorf("warm backend %q is limited by pressure", backendName)
	}
	if s.backendTierBlockedForWarm(pool.Name, backendName) {
		return fmt.Errorf("warm backend %q is blocked by tier policy", backendName)
	}

	ttl := resolveWarmTTL(cfg)
	request := model.AllocationRequest{
		Pool:    pool.Name,
		Backend: &backendName,
	}
	// The runner is created before a job arrives. Its provider deadline has to
	// cover the idle warm hold and a full job after that hold, or Kubernetes
	// activeDeadlineSeconds (and VM launchers) reap it while it is still warm.
	jobBudget := cfg.MaxJobDuration
	if jobBudget <= 0 {
		jobBudget = s.cfg.Broker.DefaultJobTimeout
	}
	if jobBudget < 0 {
		jobBudget = 0
	}
	request.JobTimeout = ttl + jobBudget

	selection, err := s.reserveForBackend(pool, backendName)
	if err != nil {
		return err
	}
	if selection != backendName {
		return fmt.Errorf("expected warm reservation for %s, got %s", backendName, selection)
	}

	allocation := model.AllocationStatus{
		ID:              newID(),
		Pool:            pool.Name,
		SelectedBackend: backendName,
		CorrelationID:   "",
		Metadata:        map[string]string{backend.MetadataLaunchModeKey: launchModeWarm},
		Tenant:          "",
		PriorityClass:   "",
		CreatedAt:       now,
		ExpiresAt:       now.Add(request.JobTimeout),
		State:           model.StateReserved,
	}

	backendImpl, ok := s.registry.Get(backendName)
	if !ok {
		s.release(context.Background(), pool, backendName, allocation)
		return fmt.Errorf("backend implementation missing: %s", backendName)
	}

	// Persist the reservation before the provider can start a runner.
	if err := s.saveReservedAllocation(allocation, pool); err != nil {
		s.release(context.Background(), pool, backendName, allocation)
		return err
	}

	provisioned, err := backendImpl.Provision(context.Background(), request, allocation)
	if err != nil {
		s.abandonReservedAllocation(context.Background(), pool, allocation, model.StateFailed, err.Error())
		s.recordBackendFailure(pool, backendName, err, now)
		return err
	}
	s.recordBackendSuccess(pool, backendName, now)

	allocation.RunnerLabel = provisioned.RunnerLabel
	allocation.State = model.StateWarm
	allocation.Metadata = withLaunchModeMetadata(
		backend.WithCapabilitiesMetadata(cfg, provisioned.Metadata),
		launchModeWarm,
	)
	allocation.ExpiresAt = now.Add(ttl)
	// Kubernetes registers the runner inside Provision (JIT config). Recording
	// that keeps a broker restart from treating the warm pod as never registered
	// and expiring it before warmTTL.
	if strings.TrimSpace(provisioned.Metadata["github_runner_id"]) != "" {
		registered := now
		allocation.RegisteredAt = &registered
	}
	_, saved, err := s.store.UpdateAllocation(allocation.ID, func(current *model.AllocationStatus) bool {
		if current.State != model.StateReserved {
			return false
		}
		*current = allocation
		return true
	})
	if err != nil || !saved {
		s.cleanupAllocation(context.Background(), allocation)
		if err != nil {
			return err
		}
		return ErrAllocationCanceled
	}
	return nil
}

func (s *Service) reserveForBackend(pool model.PoolConfig, backendName model.BackendName) (model.BackendName, error) {
	request := model.AllocationRequest{
		Pool:    pool.Name,
		Backend: &backendName,
	}
	return s.reserve(pool, request)
}

func (s *Service) filterBackendsByAdmission(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, model.AllocationRequest, bool, error) {
	if s.admission == nil {
		return pool, request, false, nil
	}
	filtered, err := s.admission.filter(pool, request, s.now())
	if err != nil {
		if request.Backend != nil {
			reason := "circuit-open"
			if errors.Is(err, ErrBackendRateLimited) {
				reason = "rate-limited"
			}
			s.observer.ObserveBackendAdmissionRejected(pool.Name, *request.Backend, reason)
			if errors.Is(err, ErrBackendRateLimited) {
				fallbackRequest := request
				fallbackRequest.Backend = nil
				fallback, fallbackErr := s.admission.filter(pool, fallbackRequest, s.now())
				if fallbackErr == nil {
					s.observeAdmissionRejections(pool, fallback)
					return fallback, fallbackRequest, true, nil
				}
				return model.PoolConfig{}, request, false, fmt.Errorf("pinned backend %q is rate-limited and no fallback backend is available: %w", *request.Backend, fallbackErr)
			}
		}
		return model.PoolConfig{}, request, false, err
	}
	s.observeAdmissionRejections(pool, filtered)
	return filtered, request, false, nil
}

func (s *Service) observeAdmissionRejections(pool model.PoolConfig, filtered model.PoolConfig) {
	for name := range pool.Backends {
		if _, ok := filtered.Backends[name]; !ok {
			decision := s.admission.allow(pool.Name, name, pool.Backends[name], s.now(), false, false)
			if !decision.Allowed {
				s.observer.ObserveBackendAdmissionRejected(pool.Name, name, decision.Reason)
			}
		}
	}
}

func withoutBackend(pool model.PoolConfig, name model.BackendName) model.PoolConfig {
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	for candidate, cfg := range pool.Backends {
		if candidate == name {
			continue
		}
		filtered.Backends[candidate] = cfg
	}
	return filtered
}

func (s *Service) pressureRunnerLimit(name model.BackendName) int {
	if !s.cfg.Broker.TierRouting.Enabled {
		return 0
	}
	decision, ok := s.tierMgr.Decision("", name)
	if !ok || decision.Stale {
		return 0
	}
	return decision.RunnerLimit
}

func (s *Service) pressureLimitReached(name model.BackendName) bool {
	limit := s.pressureRunnerLimit(name)
	return limit > 0 && s.store.CountBackendActive(name) >= limit
}

// Filter before cached tier selection (and all of its fallback modes) or
// any runner reservation, warm adoption, or backend provisioning.
func (s *Service) filterFreshPressure(ctx context.Context, pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	removed := false
	for name, cfg := range pool.Backends {
		if !cfg.Enabled || (request.Backend != nil && *request.Backend != name) {
			continue
		}
		safe := func(query string) bool {
			return ctx.Err() == nil && s.freshPressureCheck != nil && s.freshPressureCheck(ctx, query) && ctx.Err() == nil
		}
		failed := ""
		for _, check := range s.cfg.Broker.TierRouting.BackendAdmissionChecks[name] {
			if !safe(check.Query) {
				failed = check.Name
				break
			}
		}
		if failed == "" && strings.TrimSpace(cfg.FreshPressureQuery) != "" && !safe(cfg.FreshPressureQuery) {
			failed = "pool pressure"
		}
		if failed == "" {
			continue
		}
		s.observer.ObserveTierBlocked(pool.Name, name, "fresh_evidence")
		if request.Backend != nil {
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q failed fresh admission check %q: %w", name, failed, ErrBackendTierBlocked)
		}
		pool = withoutBackend(pool, name)
		removed = true
	}
	if removed && len(pool.Backends) == 0 {
		return model.PoolConfig{}, fmt.Errorf("pool %q has no fresh safe pressure reading: %w", pool.Name, ErrBackendTierBlocked)
	}
	return pool, nil
}

// Keep the decisions used for rejection so the pending log can describe them.
type tierPolicyBlockError struct {
	error
	blocked map[model.BackendName]tier.Decision
}

func (e *tierPolicyBlockError) Unwrap() error { return e.error }

func (e *tierPolicyBlockError) capacityCaps() string {
	details := make([]string, 0, len(e.blocked))
	for backend, decision := range e.blocked {
		if !decision.Stale && decision.WinningRule != "" {
			details = append(details, string(backend)+"="+formatTierBlockDetail(decision))
		}
	}
	sort.Strings(details)
	return strings.Join(details, ",")
}

func (s *Service) filterBackendsByTierState(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	if !s.cfg.Broker.TierRouting.Enabled || s.tierMgr == nil {
		return pool, nil
	}
	eligible, deprioritized, blocked := s.tierEligibleBackends(pool)
	if request.Backend != nil {
		if _, ok := pool.Backends[*request.Backend]; !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if s.pressureLimitReached(*request.Backend) {
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q has reached its pressure limit: %w", *request.Backend, scheduler.ErrNoCapacity)
		}
		if s.pinnedBackendAllowedByTier(pool.Name, *request.Backend) {
			return pool, nil
		}
		if _, ok := eligible.Backends[*request.Backend]; ok {
			return eligible, nil
		}
		if _, ok := deprioritized.Backends[*request.Backend]; ok {
			return deprioritized, nil
		}
		decision := blocked[*request.Backend]
		s.observer.ObserveTierBlocked(pool.Name, *request.Backend, tierBlockReason(decision))
		return model.PoolConfig{}, fmt.Errorf("pinned backend %q is blocked by tier policy: %w", *request.Backend, ErrBackendTierBlocked)
	}
	if len(eligible.Backends) > 0 {
		return eligible, nil
	}
	if len(deprioritized.Backends) > 0 {
		s.observer.ObserveTierFallback(pool.Name, "deprioritize", "approaching")
		return deprioritized, nil
	}
	// Tier-eligible backends without a free slot were omitted above. Their
	// temporary capacity shortage must not make the remaining tier-blocked
	// backends look like an all-backends policy rejection.
	for name, cfg := range pool.Backends {
		if _, denied := blocked[name]; !denied && cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
			return model.PoolConfig{}, scheduler.ErrNoCapacity
		}
	}
	if len(blocked) == 0 {
		return pool, nil
	}

	mode := normalizeTierFailureMode(s.cfg.Broker.TierRouting.FailureMode)
	var cause error
	switch mode {
	case tier.FailureModeBlock:
		s.observer.ObserveTierFallback(pool.Name, mode, "all-backends-blocked")
		cause = fmt.Errorf("%w for pool %q", ErrBackendTierBlocked, pool.Name)
	case tier.FailureModeFallback:
		fallback := filterTierFallbackBackends(pool, s.cfg.Broker.TierRouting.FallbackBackends)
		if len(fallback.Backends) > 0 {
			s.observer.ObserveTierFallback(pool.Name, mode, "fallback-backends")
			return fallback, nil
		}
		s.observer.ObserveTierFallback(pool.Name, mode, "fallback-empty")
		cause = fmt.Errorf("%w for pool %q: no fallback backends available", ErrBackendTierBlocked, pool.Name)
	default:
		allExceeded := true
		for _, dec := range blocked {
			if dec.Stale || dec.State == tier.StateUnknown || dec.Action != tier.ActionDisable || dec.State != tier.StateExceeded {
				allExceeded = false
				break
			}
		}
		if !allExceeded {
			s.observer.ObserveTierFallback(pool.Name, tier.FailureModePassThrough, "pass-through")
			return pool, nil
		}
		s.observer.ObserveTierFallback(pool.Name, "blocked", "all-backends-exceeded")
		cause = fmt.Errorf("%w for pool %q: all backends disabled by tier policy", ErrBackendTierBlocked, pool.Name)
	}
	return model.PoolConfig{}, &tierPolicyBlockError{error: cause, blocked: blocked}
}

func (s *Service) tierEligibleBackends(pool model.PoolConfig) (model.PoolConfig, model.PoolConfig, map[model.BackendName]tier.Decision) {
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	deprioritized := pool
	deprioritized.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	blocked := map[model.BackendName]tier.Decision{}
	for name, cfg := range pool.Backends {
		if cfg.Enabled && cfg.Healthy && s.pressureLimitReached(name) {
			continue
		}
		decision, ok := s.tierMgr.Decision(pool.Name, name)
		if !ok {
			decision = tier.Decision{
				Pool:    pool.Name,
				Backend: name,
				State:   tier.StateUnknown,
				Action:  tier.ActionDisable,
				Reason:  "missing tier data",
			}
		}
		if s.tierDecisionAllowsBackendNormally(decision) {
			if !s.backendHasFreeSchedulerCapacity(pool, name, cfg) {
				continue
			}
			filtered.Backends[name] = cfg
			continue
		}
		if tierDecisionIsDeprioritized(decision) {
			if !s.backendHasFreeSchedulerCapacity(pool, name, cfg) {
				continue
			}
			deprioritized.Backends[name] = cfg
			continue
		}
		blocked[name] = decision
		s.observer.ObserveTierBlocked(pool.Name, name, tierBlockReason(decision))
	}
	return filtered, deprioritized, blocked
}

func (s *Service) pinnedBackendAllowedByTier(pool model.PoolName, backendName model.BackendName) bool {
	decision, ok := s.tierMgr.Decision(pool, backendName)
	if !ok {
		decision = tier.Decision{
			Pool:    pool,
			Backend: backendName,
			State:   tier.StateUnknown,
			Action:  tier.ActionDisable,
			Reason:  "missing tier data",
		}
	}
	if decision.Action == tier.ActionObserveOnly {
		return true
	}
	if decision.Stale || decision.State == tier.StateUnknown {
		return normalizeTierFailureMode(s.cfg.Broker.TierRouting.FailureMode) == tier.FailureModePassThrough
	}
	if decision.State == tier.StateHealthy {
		return true
	}
	if decision.State == tier.StateApproaching {
		return decision.Action != tier.ActionDisable
	}
	return false
}

func (s *Service) tierDecisionAllowsBackendNormally(decision tier.Decision) bool {
	if decision.Action == tier.ActionObserveOnly {
		return true
	}
	if decision.Stale || decision.State == tier.StateUnknown {
		return normalizeTierFailureMode(s.cfg.Broker.TierRouting.FailureMode) == tier.FailureModePassThrough
	}
	if decision.State == tier.StateHealthy {
		return true
	}
	return false
}

func tierDecisionIsDeprioritized(decision tier.Decision) bool {
	return !decision.Stale && decision.State == tier.StateApproaching && decision.Action == tier.ActionDeprioritize
}

func (s *Service) backendTierBlockedForWarm(pool model.PoolName, backendName model.BackendName) bool {
	if !s.cfg.Broker.TierRouting.Enabled || s.tierMgr == nil {
		return false
	}
	decision, ok := s.tierMgr.Decision(pool, backendName)
	if !ok {
		return normalizeTierFailureMode(s.cfg.Broker.TierRouting.FailureMode) == tier.FailureModeBlock
	}
	if decision.Action == tier.ActionObserveOnly {
		return false
	}
	if decision.Stale || decision.State == tier.StateUnknown {
		return normalizeTierFailureMode(s.cfg.Broker.TierRouting.FailureMode) == tier.FailureModeBlock
	}
	return decision.State == tier.StateExceeded || (decision.State == tier.StateApproaching && decision.Action == tier.ActionDisable)
}

func (s *Service) backendHasFreeSchedulerCapacity(pool model.PoolConfig, backendName model.BackendName, cfg model.BackendConfig) bool {
	if !cfg.Enabled || !cfg.Healthy || cfg.MaxRunners <= 0 {
		return false
	}
	active := s.backendActiveCount(pool, backendName)
	if !s.cfg.Broker.LiveCapacity.Enabled || s.capacityMgr == nil {
		return active < cfg.MaxRunners
	}
	snap, ok := s.capacityMgr.Get(backendName)
	_, available, _ := capacity.EffectiveMaxRunners(cfg.MaxRunners, active, snap, ok, s.cfg.Broker.LiveCapacity.FailureMode)
	return available
}

func (s *Service) backendActiveCount(pool model.PoolConfig, backendName model.BackendName) int {
	if pool.FairShare.Enabled {
		if s.fairShare != nil {
			return s.fairShare.Active(pool.Name, backendName)
		}
		return 0
	}
	return s.schedulerForPool(pool).Active(pool.Name, backendName)
}

// filterBackendsByBudget removes backends whose daily/monthly allocation budget
// is exhausted. Pinned over-budget requests fail with ErrBackendBudgetExceeded.
// When every remaining backend is over budget the request fails with a clear error.
func (s *Service) filterBackendsByBudget(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	if s.budgets == nil {
		return pool, nil
	}
	now := s.now()
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	overBudget := 0
	budgeted := 0
	for name, cfg := range pool.Backends {
		if !cfg.Budget.Enabled {
			// Keep non-budgeted backends so they remain selectable fallbacks.
			filtered.Backends[name] = cfg
			continue
		}
		budgeted++
		decision := s.budgets.Allow(pool.Name, name, cfg.Budget, now)
		if decision.Allowed {
			filtered.Backends[name] = cfg
			continue
		}
		overBudget++
		s.observer.ObserveBudgetBlocked(pool.Name, name, decision.Reason)
		logAllocationEvent(context.Background(), "budget_skip", map[string]string{
			"pool":    string(pool.Name),
			"backend": string(name),
			"reason":  decision.Reason,
			"daily":   fmt.Sprintf("%d/%d", decision.DailyUsed, decision.DailyLimit),
			"monthly": fmt.Sprintf("%d/%d", decision.MonthlyUsed, decision.MonthlyLimit),
		})
	}
	// When every budgeted backend is exhausted, drop remaining entries that are
	// disabled/unhealthy so the caller gets a clear budget error rather than a
	// generic no-capacity miss on leftover disabled map entries.
	if budgeted > 0 && overBudget == budgeted {
		usable := 0
		for _, cfg := range filtered.Backends {
			if cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
				usable++
			}
		}
		if usable == 0 {
			filtered.Backends = map[model.BackendName]model.BackendConfig{}
		}
	}

	if request.Backend != nil {
		cfg, ok := pool.Backends[*request.Backend]
		if !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if !cfg.Budget.Enabled {
			return filtered, nil
		}
		decision := s.budgets.Allow(pool.Name, *request.Backend, cfg.Budget, now)
		if decision.Allowed {
			return filtered, nil
		}
		s.observer.ObserveBudgetBlocked(pool.Name, *request.Backend, decision.Reason)
		return model.PoolConfig{}, fmt.Errorf("pinned backend %q is over budget (%s): %w", *request.Backend, decision.Reason, ErrBackendBudgetExceeded)
	}

	if len(filtered.Backends) == 0 {
		if budgeted > 0 && overBudget == budgeted {
			return model.PoolConfig{}, fmt.Errorf("all eligible backends for pool %q are over budget: %w", pool.Name, ErrBackendBudgetExceeded)
		}
		return model.PoolConfig{}, fmt.Errorf("%w for pool %q after budget filtering", scheduler.ErrNoCapacity, pool.Name)
	}
	return filtered, nil
}

func (s *Service) recordBudgetUsage(pool model.PoolConfig, backendName model.BackendName) {
	if s.budgets == nil {
		return
	}
	cfg, ok := pool.Backends[backendName]
	if !ok || !cfg.Budget.Enabled {
		return
	}
	s.budgets.Record(pool.Name, backendName, cfg.Budget, s.now())
	decision := s.budgets.Snapshot(pool.Name, backendName, cfg.Budget, s.now())
	s.observer.ObserveBudgetUsage(pool.Name, backendName, decision.DailyUsed, decision.DailyLimit, decision.MonthlyUsed, decision.MonthlyLimit)
}

// filterBackendsByLiveCapacity removes backends whose cached provider capacity
// reports no free slots, and clamps MaxRunners on the pool snapshot so the
// scheduler never intentionally exceeds the lower of configured and provider
// limits. Local scheduler reservation remains the final broker concurrency
// authority; provider reservation rejection still falls back at provision time.
func (s *Service) filterBackendsByLiveCapacity(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	if !s.cfg.Broker.LiveCapacity.Enabled || s.capacityMgr == nil {
		return pool, nil
	}

	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	skippedLive := 0
	for name, cfg := range pool.Backends {
		if !cfg.Enabled || !cfg.Healthy || cfg.MaxRunners <= 0 {
			// Preserve disabled entries so pool shape stays intact for diagnostics,
			// but do not treat them as live-capacity candidates.
			filtered.Backends[name] = cfg
			continue
		}
		active := s.backendActiveCount(pool, name)
		snap, ok := s.capacityMgr.Get(name)
		effectiveMax, available, reason := capacity.EffectiveMaxRunners(cfg.MaxRunners, active, snap, ok, s.cfg.Broker.LiveCapacity.FailureMode)
		s.observer.ObserveLiveCapacityDecision(pool.Name, name, reason, effectiveMax)
		if !available {
			skippedLive++
			// Mark unhealthy so the scheduler cannot select this backend for this attempt.
			cfg.Healthy = false
			filtered.Backends[name] = cfg
			logAllocationEvent(context.Background(), "live_capacity_skip", map[string]string{
				"pool":    string(pool.Name),
				"backend": string(name),
				"reason":  reason,
				"active":  fmt.Sprintf("%d", active),
			})
			continue
		}
		if effectiveMax > 0 && effectiveMax < cfg.MaxRunners {
			cfg.MaxRunners = effectiveMax
		}
		filtered.Backends[name] = cfg
	}

	if request.Backend != nil {
		cfg, ok := pool.Backends[*request.Backend]
		if !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if !cfg.Enabled || !cfg.Healthy || cfg.MaxRunners <= 0 {
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q is not available: %w", *request.Backend, scheduler.ErrNoCapacity)
		}
		active := s.backendActiveCount(pool, *request.Backend)
		snap, hasSnap := s.capacityMgr.Get(*request.Backend)
		effectiveMax, available, reason := capacity.EffectiveMaxRunners(cfg.MaxRunners, active, snap, hasSnap, s.cfg.Broker.LiveCapacity.FailureMode)
		if !available {
			s.observer.ObserveLiveCapacityDecision(pool.Name, *request.Backend, reason, effectiveMax)
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q live capacity exhausted (%s): %w", *request.Backend, reason, ErrBackendLiveCapacity)
		}
		if effectiveMax > 0 && effectiveMax < cfg.MaxRunners {
			cfg.MaxRunners = effectiveMax
		}
		pinned := pool
		pinned.Backends = map[model.BackendName]model.BackendConfig{*request.Backend: cfg}
		return pinned, nil
	}

	if !poolHasSchedulableBackend(filtered) {
		if skippedLive > 0 {
			return model.PoolConfig{}, fmt.Errorf("%w for pool %q: all backends exhausted by live capacity", ErrBackendLiveCapacity, pool.Name)
		}
		return model.PoolConfig{}, fmt.Errorf("%w for pool %q after live capacity filtering", scheduler.ErrNoCapacity, pool.Name)
	}
	return filtered, nil
}

func poolHasSchedulableBackend(pool model.PoolConfig) bool {
	for _, cfg := range pool.Backends {
		if cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
			return true
		}
	}
	return false
}

func filterTierFallbackBackends(pool model.PoolConfig, fallbackBackends []model.BackendName) model.PoolConfig {
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	allowed := map[model.BackendName]struct{}{}
	for _, backendName := range fallbackBackends {
		allowed[backendName] = struct{}{}
	}
	for name, cfg := range pool.Backends {
		if _, ok := allowed[name]; ok {
			filtered.Backends[name] = cfg
		}
	}
	return filtered
}

func normalizeTierFailureMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case tier.FailureModeBlock:
		return tier.FailureModeBlock
	case tier.FailureModeFallback:
		return tier.FailureModeFallback
	default:
		return tier.FailureModePassThrough
	}
}

func tierBlockReason(decision tier.Decision) string {
	if decision.State == "" {
		return "unknown"
	}
	if decision.Stale {
		return "stale-" + decision.State
	}
	return decision.State
}

func (s *Service) recordBackendFailure(pool model.PoolConfig, backendName model.BackendName, err error, now time.Time) {
	reason, ok := backend.FailureReason(err)
	if !ok {
		return
	}
	s.recordBackendFailureClass(pool, backendName, reason, now)
}

func (s *Service) recordBackendFailureClass(pool model.PoolConfig, backendName model.BackendName, reason string, now time.Time) {
	reason = backend.NormalizeFailureReason(reason)
	if reason == "" || s.admission == nil {
		return
	}
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return
	}
	from, to, changed := s.admission.recordFailure(pool.Name, backendName, cfg, reason, now)
	if !changed {
		return
	}
	s.observer.ObserveBackendCircuitTransition(pool.Name, backendName, from, to, reason)
	logAllocationEvent(context.Background(), "backend_circuit_opened", map[string]string{
		"pool":    string(pool.Name),
		"backend": string(backendName),
		"from":    from,
		"to":      to,
		"reason":  reason,
	})
}

func (s *Service) recordBackendSuccess(pool model.PoolConfig, backendName model.BackendName, now time.Time) {
	if s.admission == nil {
		return
	}
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return
	}
	from, to, reason, changed := s.admission.recordSuccess(pool.Name, backendName, cfg, now)
	if !changed {
		return
	}
	s.observer.ObserveBackendCircuitTransition(pool.Name, backendName, from, to, reason)
	logAllocationEvent(context.Background(), "backend_circuit_closed", map[string]string{
		"pool":    string(pool.Name),
		"backend": string(backendName),
		"from":    from,
		"to":      to,
		"reason":  reason,
	})
}

func (s *Service) recordBackendProbeSuccess(pool model.PoolConfig, backendName model.BackendName, now time.Time) {
	if s.admission == nil {
		return
	}
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return
	}
	from, to, reason, changed := s.admission.recordProbeSuccess(pool.Name, backendName, cfg, now)
	if !changed {
		return
	}
	s.observer.ObserveBackendCircuitTransition(pool.Name, backendName, from, to, reason)
	logAllocationEvent(context.Background(), "backend_circuit_closed", map[string]string{
		"pool":    string(pool.Name),
		"backend": string(backendName),
		"from":    from,
		"to":      to,
		"reason":  reason,
	})
}

func (s *Service) validateWarmBackend(pool model.PoolConfig, backendName model.BackendName) error {
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return fmt.Errorf("backend %q is not configured for pool %q", backendName, pool.Name)
	}
	if !cfg.Enabled {
		return fmt.Errorf("backend %q is not enabled", backendName)
	}
	if !cfg.Healthy {
		return fmt.Errorf("backend %q is unhealthy", backendName)
	}
	if !isWarmProvisionableBackend(backendName, cfg) {
		return fmt.Errorf("backend %q does not support warm provisioning", backendName)
	}
	return nil
}

func sortWarmByExpiration(warm []model.AllocationStatus) {
	sort.Slice(warm, func(i, j int) bool {
		if !warm[i].ExpiresAt.Equal(warm[j].ExpiresAt) {
			return warm[i].ExpiresAt.Before(warm[j].ExpiresAt)
		}
		return warm[i].ID < warm[j].ID
	})
}

func withLaunchModeMetadata(metadata map[string]string, mode string) map[string]string {
	if mode == "" {
		return metadata
	}
	cloned := copyStringMap(metadata)
	cloned[backend.MetadataLaunchModeKey] = mode
	return cloned
}

func copyStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return map[string]string{}
	}
	copied := make(map[string]string, len(source))
	for key, value := range source {
		copied[key] = value
	}
	return copied
}

func (s *Service) resolvePool(name model.PoolName) (model.PoolConfig, error) {
	if name == "" {
		name = s.cfg.Broker.DefaultPool
	}
	for _, pool := range s.cfg.Pools {
		if pool.Name == name {
			if len(s.cfg.Broker.BackendLimits) > 0 {
				backendsCopy := make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
				for bName, bCfg := range pool.Backends {
					if limit, ok := s.cfg.Broker.BackendLimits[bName]; ok && limit > 0 {
						if bCfg.CrossPoolMaxRunners == 0 || limit < bCfg.CrossPoolMaxRunners {
							bCfg.CrossPoolMaxRunners = limit
						}
					}
					backendsCopy[bName] = bCfg
				}
				pool.Backends = backendsCopy
			}
			return pool, nil
		}
	}
	return model.PoolConfig{}, ErrUnknownPool
}

func (s *Service) schedulerForPool(pool model.PoolConfig) scheduler.Scheduler {
	if s.scheds == nil {
		return scheduler.NewRoundRobin()
	}
	return s.scheds.ForPool(pool)
}

func (s *Service) reserve(pool model.PoolConfig, request model.AllocationRequest) (model.BackendName, error) {
	if request.Backend != nil {
		return s.reserveScheduled(pool, request)
	}
	if pool.EffectiveRoutingMode() != model.RoutingOverflow {
		// Keep the ring stable across request-specific filters. Disabled entries
		// retain their place in the ring but cannot be reserved.
		if configured, err := s.resolvePool(pool.Name); err == nil && len(configured.Backends) > len(pool.Backends) {
			backends := make(map[model.BackendName]model.BackendConfig, len(configured.Backends))
			for name, cfg := range configured.Backends {
				cfg.Enabled = false
				backends[name] = cfg
			}
			for name, cfg := range pool.Backends {
				backends[name] = cfg
			}
			pool.Backends = backends
		}
		return s.reserveScheduled(pool, request)
	}
	if locals := localBackends(pool); len(locals.Backends) > 0 && fallbackTarget(pool) == "cloud" {
		selected, err := s.reserveOverflowLane(locals, request)
		if !errors.Is(err, scheduler.ErrNoCapacity) {
			return selected, err
		}
		clear(locals.Backends)
		for name, cfg := range pool.Backends {
			if isCloudFallback(name) {
				locals.Backends[name] = cfg
			}
		}
		pool = locals
	}
	return s.reserveOverflowLane(pool, request)
}

func (s *Service) reserveOverflowLane(pool model.PoolConfig, request model.AllocationRequest) (model.BackendName, error) {
	if s.qualityAwareEnabled() {
		return s.reserveQualityAware(pool, request)
	}
	return s.reserveScheduled(pool, request)
}

func backendNamePtr(name model.BackendName) *model.BackendName { return &name }

func arcFirstWaits(cfg model.ARCFirstConfig) (time.Duration, time.Duration) {
	wait, poll := cfg.SaturationWait, cfg.PollInterval
	if poll <= 0 {
		poll = defaultARCPollInterval
	}
	return wait, poll
}

func hasFallbackBackend(pool model.PoolConfig) bool {
	for name, cfg := range pool.Backends {
		if name != model.BackendARC && cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
			return true
		}
	}
	return false
}

// fallbackBackends keeps each configured target other than ARC.
func fallbackBackends(pool model.PoolConfig) model.PoolConfig {
	return withoutBackend(pool, model.BackendARC)
}

// localBackends keeps the eligible non-cloud targets.
func localBackends(pool model.PoolConfig) model.PoolConfig {
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig)
	for name, cfg := range pool.Backends {
		if !isCloudFallback(name) && cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
			filtered.Backends[name] = cfg
		}
	}
	return filtered
}

// localReservationFallback stays inside the filtered lane and only retries a
// Kubernetes backend after a Kubernetes capacity conflict. It never widens
// the repository, capabilities, budget, or explicit-pin policy.
func localReservationFallback(pool model.PoolConfig, rejected model.BackendName) model.PoolConfig {
	isKubernetes := func(name model.BackendName, cfg model.BackendConfig) bool {
		return !isCloudFallback(name) && (name == model.BackendKubernetes || name == model.BackendARC || cfg.Driver == "kubernetes")
	}
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig)
	if !isKubernetes(rejected, pool.Backends[rejected]) {
		return filtered
	}
	for name, cfg := range pool.Backends {
		if name != rejected && cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 && isKubernetes(name, cfg) {
			filtered.Backends[name] = cfg
		}
	}
	return filtered
}

func isCloudFallback(name model.BackendName) bool {
	switch name {
	case model.BackendAzureVM, model.BackendAzureFunctions, model.BackendEC2,
		model.BackendGCE, model.BackendCloudRun, model.BackendLambda, model.BackendCodeBuild,
		model.BackendAzureContainerAppsJobs, model.BackendGCPCloudBuild:
		return true
	default:
		return false
	}
}

func arcUnavailableReason(cfg model.BackendConfig, configured bool) string {
	if !configured {
		return "not-configured"
	}
	if !cfg.Enabled {
		return "disabled"
	}
	if !cfg.Healthy {
		return "unhealthy"
	}
	if cfg.MaxRunners <= 0 {
		return "no-capacity-configured"
	}
	return "unavailable"
}

// fallbackTarget names the lane an ARC fallback will actually use: "cloud" only
// when a cloud backend is in the fallback set, otherwise "local" (for example
// kubernetes-desktop on pools whose cloud backends are disabled).
func fallbackTarget(fallback model.PoolConfig) string {
	for name, cfg := range fallback.Backends {
		if isCloudFallback(name) && cfg.Enabled && cfg.Healthy && cfg.MaxRunners > 0 {
			return "cloud"
		}
	}
	return "local"
}

func logARCFallback(ctx context.Context, pool model.PoolName, reason, target string) {
	logAllocationEvent(ctx, "arc_fallback", map[string]string{
		"pool":            string(pool),
		"backend":         string(model.BackendARC),
		"fallback_to":     target,
		"fallback_reason": reason,
	})
}

func isARCUnavailableFailure(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	reason, ok := backend.FailureReason(err)
	if !ok {
		return false
	}
	switch reason {
	case backend.FailureReasonTimeout, backend.FailureReasonTransport, backend.FailureReasonServerError, backend.FailureReasonProbeFailed:
		return true
	default:
		return false
	}
}

func arcFailureReason(err error) string {
	if reason, ok := backend.FailureReason(err); ok {
		return reason
	}
	return "unavailable"
}

func (s *Service) reserveScheduled(pool model.PoolConfig, request model.AllocationRequest) (model.BackendName, error) {
	if pool.FairShare.Enabled {
		if s.fairShare == nil {
			return scheduler.NewPriorityFairShare().Reserve(pool, request)
		}
		return s.fairShare.Reserve(pool, request)
	}
	return s.schedulerForPool(pool).Reserve(pool, request)
}

func (s *Service) qualityAwareEnabled() bool {
	return s != nil && s.cfg.Broker.QualityAware.Enabled && s.quality != nil
}

// reserveQualityAware ranks eligible backends by free slots and rolling quality
// stats, then reserves the best candidate through the normal scheduler path
// (preserving fair-share quotas and active accounting). Pins and prior
// capability/tier/live-capacity filters still apply; provision fallbacks re-enter
// this path with the failed backend removed from the pool snapshot.
func (s *Service) reserveQualityAware(pool model.PoolConfig, request model.AllocationRequest) (model.BackendName, error) {
	now := s.now()
	candidates := make([]quality.Candidate, 0, len(pool.Backends))
	snapshots := map[model.BackendName]quality.Snapshot{}

	for name, cfg := range pool.Backends {
		if !cfg.Enabled || !cfg.Healthy || cfg.MaxRunners <= 0 {
			continue
		}
		active := s.backendActiveCount(pool, name)
		free := cfg.MaxRunners - active
		if free <= 0 {
			continue
		}
		// When live capacity is enabled, MaxRunners on the pool snapshot is already
		// clamped; free slots here therefore include that ceiling.
		candidates = append(candidates, quality.Candidate{Backend: name, FreeSlots: free})
		snapshots[name] = s.quality.Snapshot(pool.Name, name, now)
	}

	if len(candidates) == 0 {
		return "", scheduler.ErrNoCapacity
	}

	weights := quality.Weights{
		FreeSlots:      s.cfg.Broker.QualityAware.Weights.FreeSlots,
		SuccessRate:    s.cfg.Broker.QualityAware.Weights.SuccessRate,
		Latency:        s.cfg.Broker.QualityAware.Weights.Latency,
		CapacityErrors: s.cfg.Broker.QualityAware.Weights.CapacityErrors,
	}
	ranked := quality.Score(candidates, snapshots, weights)
	if len(ranked) == 0 {
		return "", scheduler.ErrNoCapacity
	}

	// Try highest-score first; if the scheduler rejects (race on capacity or
	// fair-share quota), walk the ranked list so quality still prefers better
	// backends while respecting pins/capabilities already applied to the pool.
	var lastErr error
	for _, result := range ranked {
		s.observer.ObserveQualityScore(pool.Name, result.Backend, result.Score, result.SuccessRate, result.P95Ready, result.CapacityErrors, result.FreeSlots)
		pinned := result.Backend
		attempt := request
		attempt.Backend = &pinned
		selected, err := s.reserveScheduled(pool, attempt)
		if err == nil {
			reason := result.Reason
			if reason == "" {
				reason = "highest-score"
			}
			s.observer.ObserveQualitySelection(pool.Name, selected, reason, result.Score)
			logAllocationEvent(context.Background(), "quality_selection", map[string]string{
				"pool":            string(pool.Name),
				"backend":         string(selected),
				"reason":          reason,
				"score":           fmt.Sprintf("%.4f", result.Score),
				"free_slots":      fmt.Sprintf("%d", result.FreeSlots),
				"success_rate":    fmt.Sprintf("%.4f", result.SuccessRate),
				"p95_ready_ms":    fmt.Sprintf("%d", result.P95Ready.Milliseconds()),
				"capacity_errors": fmt.Sprintf("%d", result.CapacityErrors),
				"samples":         fmt.Sprintf("%d", result.Samples),
			})
			return selected, nil
		}
		lastErr = err
		// Quota or unknown-backend errors should not silently walk peers as if
		// they were capacity misses when the request was effectively constrained.
		if errors.Is(err, scheduler.ErrQuotaExceeded) || errors.Is(err, scheduler.ErrUnknownBackend) {
			return "", err
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", scheduler.ErrNoCapacity
}

func (s *Service) recordQualitySuccess(pool model.PoolName, backendName model.BackendName, readyLatency time.Duration) {
	if s.quality == nil {
		return
	}
	s.quality.RecordSuccess(pool, backendName, readyLatency, s.now())
}

func (s *Service) recordQualityFailure(pool model.PoolName, backendName model.BackendName, capacityError bool) {
	if s.quality == nil {
		return
	}
	s.quality.RecordFailure(pool, backendName, capacityError, s.now())
}

func (s *Service) release(ctx context.Context, pool model.PoolConfig, backend model.BackendName, allocation model.AllocationStatus) {
	s.releaseWithCleanup(ctx, pool, backend, allocation, false)
}

// releaseStaleLabel frees scheduler capacity and reclaims a runner label that
// lingered after a hard kill or missing finalize callback.
func (s *Service) releaseStaleLabel(ctx context.Context, pool model.PoolConfig, backend model.BackendName, allocation model.AllocationStatus) {
	s.releaseWithCleanup(ctx, pool, backend, allocation, true)
}

func (s *Service) releaseWithCleanup(ctx context.Context, pool model.PoolConfig, backendName model.BackendName, allocation model.AllocationStatus, labelGarbage bool) {
	if pool.FairShare.Enabled {
		if s.fairShare != nil {
			s.fairShare.Release(pool.Name, backendName, allocation)
		}
		s.cleanupAllocationWithMetrics(ctx, allocation, labelGarbage)
		return
	}
	s.schedulerForPool(pool).Release(pool.Name, backendName, allocation)
	s.cleanupAllocationWithMetrics(ctx, allocation, labelGarbage)
}

func (s *Service) cleanupAllocation(ctx context.Context, allocation model.AllocationStatus) {
	s.cleanupAllocationWithMetrics(ctx, allocation, false)
}

// reclaimStaleRunnerLabel tears down provider-side resources for an allocation
// that expired without finalize and records label-garbage metrics.
func (s *Service) reclaimStaleRunnerLabel(ctx context.Context, allocation model.AllocationStatus) {
	s.cleanupAllocationWithMetrics(ctx, allocation, true)
}

func (s *Service) cleanupAllocationWithMetrics(ctx context.Context, allocation model.AllocationStatus, labelGarbage bool) {
	backendImpl, ok := s.registry.Get(allocation.SelectedBackend)
	if !ok {
		if labelGarbage {
			s.observer.ObserveLabelGarbage(allocation.Pool, allocation.SelectedBackend, labelGarbageNoCleanupHook)
		}
		return
	}
	cleanupBackend, ok := backendImpl.(backend.CleanupBackend)
	if !ok {
		// Backends without Cleanup still free broker capacity; when reclaiming
		// orphans, count the missing hook so operators can see hard-kill
		// leftovers that only expire on job-timeout TTL.
		if labelGarbage {
			s.observer.ObserveLabelGarbage(allocation.Pool, allocation.SelectedBackend, labelGarbageNoCleanupHook)
		}
		return
	}
	if err := cleanupBackend.Cleanup(ctx, allocation); err != nil {
		if labelGarbage {
			s.observer.ObserveLabelGarbage(allocation.Pool, allocation.SelectedBackend, labelGarbageCleanupFailed)
		}
		logAllocationEvent(ctx, "allocation_cleanup_failed", map[string]string{
			"allocation_id": allocationIDLabel(allocation.ID),
			"pool":          string(allocation.Pool),
			"backend":       string(allocation.SelectedBackend),
			"runner_label":  strings.TrimSpace(allocation.RunnerLabel),
			"error":         err.Error(),
		})
		log.Printf("allocation cleanup failed for %s: %v", allocation.ID, err)
		return
	}
	if labelGarbage {
		s.observer.ObserveLabelGarbage(allocation.Pool, allocation.SelectedBackend, labelGarbageReclaimed)
	}
}

// abandonReservedAllocation marks a still-reserved allocation terminal and
// releases scheduler capacity. When the CAS loses (cancel/expire won), capacity
// is left alone and the current status is returned with abandoned=false.
func (s *Service) abandonReservedAllocation(ctx context.Context, pool model.PoolConfig, allocation model.AllocationStatus, terminalState model.AllocationState, message string) (model.AllocationStatus, bool) {
	updated, ok := s.store.CompareAndMarkState(allocation.ID, model.StateReserved, terminalState, s.now(), message)
	if ok {
		s.release(ctx, pool, allocation.SelectedBackend, updated)
		return updated, true
	}
	current, found := s.store.Get(allocation.ID)
	if !found {
		return model.AllocationStatus{}, false
	}
	return current, false
}

func (s *Service) allocationCanceledDuringProvision(id string) (model.AllocationStatus, bool) {
	current, ok := s.store.Get(id)
	if !ok {
		return model.AllocationStatus{}, false
	}
	if current.State == model.StateCanceled {
		return current, true
	}
	return current, false
}

// finalizeCanceledDuringProvision runs when provision succeeded but the
// reserved→ready commit lost to cancel (or another terminal transition). Capacity
// was already released by that transition; we still must tear down the runner
// using the freshly provisioned label/metadata so labels are not left behind.
func (s *Service) finalizeCanceledDuringProvision(ctx context.Context, allocation model.AllocationStatus) (model.AllocationStatus, error) {
	// Prefer canceled state on the cleanup payload so launchers see the reason.
	cleanupStatus := allocation
	current, ok := s.store.Get(allocation.ID)
	if ok {
		cleanupStatus.State = current.State
		if cleanupStatus.Error == "" {
			cleanupStatus.Error = current.Error
		}
	} else {
		cleanupStatus.State = model.StateCanceled
	}
	// Ensure provision metadata/label reach Cleanup even if cancel ran earlier
	// without them (cancel during in-flight provision).
	cleanupStatus.RunnerLabel = allocation.RunnerLabel
	if allocation.Metadata != nil {
		cleanupStatus.Metadata = allocation.Metadata
	}
	s.cleanupAllocation(ctx, cleanupStatus)
	logAllocationEvent(ctx, "allocation_canceled_during_provision", map[string]string{
		"allocation_id": allocationIDLabel(allocation.ID),
		"pool":          string(allocation.Pool),
		"backend":       string(allocation.SelectedBackend),
		"runner_label":  allocation.RunnerLabel,
		"state":         string(cleanupStatus.State),
	})
	if !ok {
		return model.AllocationStatus{}, ErrAllocationNotFound
	}
	if current.State == model.StateCanceled {
		return current, ErrAllocationCanceled
	}
	if isTerminalAllocationState(current.State) {
		return current, fmt.Errorf("allocation %s during provision", current.State)
	}
	return current, fmt.Errorf("allocation state changed during provision: %s", current.State)
}

func allocationIDLabel(id string) string {
	return strings.TrimSpace(id)
}

func isActiveAllocationState(state model.AllocationState) bool {
	return state == model.StateReady || state == model.StateReserved
}

func isSchedulerAccountedState(state model.AllocationState) bool {
	return state == model.StateReady || state == model.StateReserved || state == model.StateWarm
}

func isTerminalAllocationState(state model.AllocationState) bool {
	switch state {
	case model.StateCompleted, model.StateFailed, model.StateCanceled, model.StateExpired, model.StateQuarantined:
		return true
	default:
		return false
	}
}

func parseCompletionState(request completionRequest) (model.AllocationState, string, error) {
	state := strings.TrimSpace(strings.ToLower(request.State))
	if state == "" {
		return model.StateCompleted, "", nil
	}

	switch state {
	case "complete", "completed", "success", "succeeded":
		return model.StateCompleted, request.Reason, nil
	case "failed", "failure", "error":
		return model.StateFailed, request.Error, nil
	case "canceled", "cancelled", "cancel":
		return model.StateCanceled, request.Reason, nil
	case "expired":
		return model.StateExpired, request.Reason, nil
	case "quarantined", "quarantine":
		return model.StateQuarantined, request.Reason, nil
	default:
		return "", "", fmt.Errorf("%w: %q", ErrInvalidCompletionState, request.State)
	}
}

func defaultCompletionMessage(state model.AllocationState) string {
	switch state {
	case model.StateCompleted:
		return "allocation completed"
	case model.StateFailed:
		return "allocation failed"
	case model.StateCanceled:
		return "allocation canceled"
	case model.StateExpired:
		return "allocation expired"
	case model.StateQuarantined:
		return "allocation quarantined"
	default:
		return ""
	}
}

func (s *Service) queueEnabled() bool {
	return s.cfg.Broker.Queue.Enabled
}

func normalizeQueueRetryAfter(cfg model.AdmissionQueueConfig) time.Duration {
	if cfg.RetryAfter > 0 {
		return cfg.RetryAfter
	}
	return 30 * time.Second
}

func normalizeQueueMaxAttempts(cfg model.AdmissionQueueConfig) int {
	if cfg.MaxAttempts > 0 {
		return cfg.MaxAttempts
	}
	return 3
}

func queueableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBackendRateLimited) {
		return false
	}
	if errors.Is(err, ErrBackendLiveCapacity) {
		return false
	}
	if errors.Is(err, ErrBackendBudgetExceeded) {
		return false
	}
	if errors.Is(err, scheduler.ErrNoCapacity) {
		return false
	}
	if errors.Is(err, ErrBackendTierBlocked) {
		return false
	}
	if backend.IsCapacityExhausted(err) {
		return false
	}
	if errors.Is(err, ErrBackendCircuitOpen) {
		return true
	}
	reason, ok := backend.FailureReason(err)
	if !ok {
		return false
	}
	switch reason {
	case backend.FailureReasonTimeout, backend.FailureReasonTransport, backend.FailureReasonThrottled, backend.FailureReasonServerError:
		return true
	default:
		return false
	}
}

func queueReason(err error) string {
	if errors.Is(err, scheduler.ErrNoCapacity) {
		return "no-capacity"
	}
	if errors.Is(err, ErrBackendTierBlocked) {
		return "tier-blocked"
	}
	if errors.Is(err, ErrBackendLiveCapacity) || backend.IsCapacityExhausted(err) {
		return "live-capacity"
	}
	if errors.Is(err, ErrBackendRateLimited) {
		return "rate-limited"
	}
	if errors.Is(err, ErrBackendBudgetExceeded) {
		return "budget-exceeded"
	}
	if errors.Is(err, ErrBackendCircuitOpen) {
		return "circuit-open"
	}
	if reason, ok := backend.FailureReason(err); ok {
		return reason
	}
	return "retryable"
}

func completionEventName(state model.AllocationState) string {
	switch state {
	case model.StateCompleted:
		return "allocation_completed"
	case model.StateFailed:
		return "allocation_failed"
	case model.StateCanceled:
		return "allocation_canceled"
	case model.StateExpired:
		return "allocation_expired"
	case model.StateQuarantined:
		return "allocation_quarantined"
	default:
		return "allocation_updated"
	}
}

func validateSchedulers(pools []model.PoolConfig, registry *scheduler.Registry) error {
	for _, pool := range pools {
		if err := registry.ValidateName(pool.Scheduler); err != nil {
			return fmt.Errorf("pool %q: %w", pool.Name, err)
		}
	}
	return nil
}

// Managed Azure runners are registered to a single repository. Exclude them
// before reservation rather than discovering incompatibility during provision.
// Empty targets retain the managed backend's configured default behavior.
func filterBackendsByRepository(pool model.PoolConfig, request model.AllocationRequest, repository string) (model.PoolConfig, error) {
	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	for name, cfg := range pool.Backends {
		if name == model.BackendAzureVM && cfg.AzureVM != nil && repository != "" && !strings.EqualFold(repository, cfg.AzureVM.Repository) {
			continue
		}
		filtered.Backends[name] = cfg
	}
	if request.Backend != nil {
		if _, ok := pool.Backends[*request.Backend]; !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if _, ok := filtered.Backends[*request.Backend]; !ok {
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q does not serve repository %q: %w", *request.Backend, repository, ErrNoMatchingBackendRepository)
		}
	}
	if len(filtered.Backends) == 0 {
		return model.PoolConfig{}, fmt.Errorf("%w for pool %q", ErrNoMatchingBackendRepository, pool.Name)
	}
	return filtered, nil
}

func filterEligibleBackends(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	required := backend.NormalizeCapabilities(request.RequiredCapabilities)
	excluded := backend.NormalizeCapabilities(request.ExcludedCapabilities)
	if len(required) == 0 && len(excluded) == 0 {
		return pool, nil
	}

	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))

	for name, cfg := range pool.Backends {
		cfg.Capabilities = backend.NormalizeCapabilities(cfg.Capabilities)
		if backendMatchesCapabilities(cfg, required, excluded) {
			filtered.Backends[name] = cfg
		}
	}

	if request.Backend != nil {
		if _, ok := pool.Backends[*request.Backend]; !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if _, ok := filtered.Backends[*request.Backend]; !ok {
			return model.PoolConfig{}, fmt.Errorf("pinned backend %q does not match the requested capabilities: %w", *request.Backend, ErrNoMatchingBackendCapabilities)
		}
		return filtered, nil
	}

	if len(filtered.Backends) == 0 {
		return model.PoolConfig{}, fmt.Errorf("%w for pool %q", ErrNoMatchingBackendCapabilities, pool.Name)
	}

	return filtered, nil
}

func filterBackendsByTimeout(pool model.PoolConfig, request model.AllocationRequest) (model.PoolConfig, error) {
	timeout := request.JobTimeout
	if timeout <= 0 {
		return pool, nil
	}

	filtered := pool
	filtered.Backends = make(map[model.BackendName]model.BackendConfig, len(pool.Backends))
	for name, cfg := range pool.Backends {
		if cfg.MaxJobDuration > 0 && timeout > cfg.MaxJobDuration {
			continue
		}
		filtered.Backends[name] = cfg
	}

	if request.Backend != nil {
		cfg, ok := pool.Backends[*request.Backend]
		if !ok {
			return model.PoolConfig{}, scheduler.ErrUnknownBackend
		}
		if cfg.MaxJobDuration > 0 && timeout > cfg.MaxJobDuration {
			return model.PoolConfig{}, fmt.Errorf("requested timeout %s exceeds backend limit %s", timeout, cfg.MaxJobDuration)
		}
		return filtered, nil
	}

	if len(filtered.Backends) == 0 {
		return model.PoolConfig{}, fmt.Errorf("%w for pool %q with timeout %s", scheduler.ErrNoCapacity, pool.Name, timeout)
	}

	return filtered, nil
}

func backendMatchesCapabilities(cfg model.BackendConfig, required, excluded []string) bool {
	capabilities := backend.CapabilitySet(cfg.Capabilities)

	for _, capability := range required {
		if _, ok := capabilities[capability]; !ok {
			return false
		}
	}

	for _, capability := range excluded {
		if _, ok := capabilities[capability]; ok {
			return false
		}
	}

	return true
}

func newID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

const defaultRegistrationTimeout = model.DefaultRegistrationTimeout

func (s *Service) effectiveRegistrationTimeout(status model.AllocationStatus) time.Duration {
	if status.Request != nil && status.Request.RegistrationTimeout > 0 {
		return status.Request.RegistrationTimeout
	}
	if pool, err := s.resolvePool(status.Pool); err == nil {
		if backendCfg, ok := pool.Backends[status.SelectedBackend]; ok && backendCfg.RegistrationTimeout > 0 {
			return backendCfg.RegistrationTimeout
		}
		if pool.RegistrationTimeout > 0 {
			return pool.RegistrationTimeout
		}
	}
	if s != nil && s.cfg.Broker.RegistrationTimeout > 0 {
		return s.cfg.Broker.RegistrationTimeout
	}
	return defaultRegistrationTimeout
}

func (s *Service) isStaticLabelBackend(poolName model.PoolName, backendName model.BackendName) bool {
	pool, err := s.resolvePool(poolName)
	if err != nil {
		return false
	}
	cfg, ok := pool.Backends[backendName]
	if !ok {
		return false
	}
	return strings.TrimSpace(cfg.RunnerLabel) != ""
}

// Claim marks an allocation as claimed by a running job.
// A claimed allocation satisfies registrationTimeout and will not expire
// early; it remains active until job_timeout or explicit completion/cancel.
func (s *Service) Claim(ctx context.Context, id string) (model.AllocationStatus, bool, error) {
	status, err := s.recordRunnerEvidence(id, true)
	if err != nil {
		return status, status.ID != "", err
	}
	s.recordRegistrationSuccess(status.Pool, status.SelectedBackend)
	logAllocationEvent(ctx, "allocation_claimed", map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(status.SelectedBackend),
		"runner_label":  strings.TrimSpace(status.RunnerLabel),
	})
	return status, true, nil
}

// Register marks an allocation as registered by a runner.
// For dynamic backends, registering satisfies registrationTimeout so the
// allocation will not expire for failure to register.
func (s *Service) Register(ctx context.Context, id string) (model.AllocationStatus, bool, error) {
	status, err := s.recordRunnerEvidence(id, false)
	if err != nil {
		return status, status.ID != "", err
	}
	s.recordRegistrationSuccess(status.Pool, status.SelectedBackend)
	logAllocationEvent(ctx, "allocation_registered", map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(status.SelectedBackend),
		"runner_label":  strings.TrimSpace(status.RunnerLabel),
	})
	return status, true, nil
}

func (s *Service) recordRunnerEvidence(id string, claim bool) (model.AllocationStatus, error) {
	now := s.now()
	status, saved, err := s.store.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		if isTerminalAllocationState(current.State) {
			return false
		}
		stampRunnerEvidence(current, now, claim)
		return true
	})
	if err != nil {
		return status, err
	}
	if status.ID == "" {
		return status, ErrAllocationNotFound
	}
	if !saved {
		return status, ErrAllocationAlreadyCompleted
	}
	return status, nil
}

func stampRunnerEvidence(status *model.AllocationStatus, now time.Time, claim bool) {
	if !status.IsRegistered() {
		status.RegisteredAt = &now
	}
	if claim {
		if !status.IsClaimed() {
			status.ClaimedAt = &now
		}
		status.IdleSince = nil
	}
}

// liveCapacityLimit names the live-capacity reason a backend has no room, or
// "" when live capacity is off or still admits work.
func (s *Service) liveCapacityLimit(name model.BackendName, cfg model.BackendConfig, active int) string {
	if !s.cfg.Broker.LiveCapacity.Enabled || s.capacityMgr == nil {
		return ""
	}
	snap, ok := s.capacityMgr.Get(name)
	if !ok {
		return ""
	}
	if _, available, reason := capacity.EffectiveMaxRunners(cfg.MaxRunners, active, snap, true, s.cfg.Broker.LiveCapacity.FailureMode); !available {
		return reason
	}
	return ""
}
