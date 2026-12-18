package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	TypeMemory   = "memory"
	TypeFile     = "file"
	TypePostgres = "postgres"

	LeaderLeaseName = "broker-background"
)

var (
	// ErrNoCapacity is returned when SaveIfCapacity would exceed max runners.
	ErrNoCapacity = errors.New("no capacity")
	// ErrConflict is returned when a compare-and-swap state transition loses.
	ErrConflict = errors.New("state conflict")
)

// Store persists allocation records. Implementations may be process-local
// (memory, file) or shared across replicas (postgres).
type Store interface {
	Save(model.AllocationStatus) error
	Delete(string) error
	Get(string) (model.AllocationStatus, bool)
	List() []model.AllocationStatus
	MarkState(string, model.AllocationState, time.Time, string) (model.AllocationStatus, bool)

	// CompareAndMarkState updates only when the current state equals expectedFrom.
	// Returns false when the allocation is missing or the state does not match.
	CompareAndMarkState(id string, expectedFrom model.AllocationState, to model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool)

	// SaveIfState replaces the full allocation record only when the current state
	// equals expectedFrom. Returns false when the allocation is missing or the
	// state does not match.
	SaveIfState(status model.AllocationStatus, expectedFrom model.AllocationState) (bool, error)

	// UpdateAllocation applies update to the latest record under the store's
	// write lock. The callback returns false to leave it unchanged. A missing
	// record returns a zero status, false, and no error. Callbacks must not
	// access the store and must copy maps or slices before modifying them.
	UpdateAllocation(id string, update func(*model.AllocationStatus) bool) (model.AllocationStatus, bool, error)

	// SaveIfCapacity saves status only when the number of scheduler-accounted
	// allocations for the same pool/backend (reserved|ready|warm), excluding this
	// allocation id, is strictly below maxRunners. When tenantQuota > 0 the same
	// rule is applied to the tenant's accounted allocations across all backends
	// in the pool. When backendLimit > 0, accounted allocations for this backend
	// across all pools must be strictly below backendLimit. Returns ErrNoCapacity
	// when any limit would be exceeded.
	SaveIfCapacity(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int) error

	// SaveIfCapacityGroup is SaveIfCapacity plus a shared cap counted across
	// groupMembers (reserved|ready|warm, excluding this id). groupCap <= 0
	// disables the extra check so callers can always use this method.
	SaveIfCapacityGroup(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int, groupMembers []model.BackendName, groupCap int) error
	// SaveWithCapacityLimits atomically admits a reservation under both fleet
	// and existing backend, tenant and group limits.
	SaveWithCapacityLimits(status model.AllocationStatus, limits CapacityLimits) error
	// CountFleetActive counts scheduler-accounted allocations plus unexpired
	// hosted holds.
	CountFleetActive() (int, error)
	// HoldHostedJob counts a GitHub-hosted job against the fleet limit. GitHub
	// has already queued the job, so a hold is recorded even when the fleet is
	// full; it then blocks new reservations until released. Repeating a key
	// returns created=false.
	HoldHostedJob(hold HostedHold) (created bool, err error)
	// ReleaseHostedJob removes the hold for a finished hosted job.
	ReleaseHostedJob(repository string, jobID int64) (released bool, err error)
	// ListHostedHolds returns the unexpired hosted holds, oldest first.
	ListHostedHolds() ([]HostedHold, error)

	// CountActive returns the number of scheduler-accounted allocations for pool/backend.
	CountActive(pool model.PoolName, backend model.BackendName) int

	// CountBackendActive returns accounted allocations for a backend across all pools.
	CountBackendActive(backend model.BackendName) int

	// CountTenantActive returns accounted allocations for a tenant in a pool (all backends).
	CountTenantActive(pool model.PoolName, tenant string) int

	// Ping reports store readiness. Memory/file always succeed.
	Ping(context.Context) error

	// Close releases resources. Safe to call multiple times.
	Close() error

	// PruneTerminal deletes terminal allocations older than retention.
	// retention <= 0 is a no-op. Returns the number of deleted records.
	PruneTerminal(now time.Time, retention time.Duration) (int, error)
}

// LeaderElector coordinates single-writer background work across replicas.
type LeaderElector interface {
	// TryAcquireLeadership attempts to hold the named lease until ttl elapses.
	// identity should be stable per process (pod name or hostname).
	TryAcquireLeadership(ctx context.Context, name, identity string, ttl time.Duration) (bool, error)
	ReleaseLeadership(ctx context.Context, name, identity string) error
}

// AdmissionStateStore persists circuit-breaker and rate-limit runtime state.
type AdmissionStateStore interface {
	LoadAdmissionState(ctx context.Context) (AdmissionStateDocument, error)
	SaveAdmissionState(ctx context.Context, doc AdmissionStateDocument) error
}

// AdmissionStateDocument is the JSON document shared across replicas.
type AdmissionStateDocument struct {
	Circuits map[string]AdmissionCircuitState `json:"circuits,omitempty"`
	Limits   map[string]AdmissionRateLimit    `json:"limits,omitempty"`
	// Budgets tracks per-backend daily/monthly allocation quotas (UTC windows).
	Budgets map[string]AdmissionBudgetState `json:"budgets,omitempty"`
}

// AdmissionBudgetState is a serializable per-backend budget counter snapshot.
type AdmissionBudgetState struct {
	DailyWindowStart   time.Time `json:"dailyWindowStart,omitempty"`
	DailyUsed          int       `json:"dailyUsed,omitempty"`
	MonthlyWindowStart time.Time `json:"monthlyWindowStart,omitempty"`
	MonthlyUsed        int       `json:"monthlyUsed,omitempty"`
}

// AdmissionCircuitState is a serializable circuit snapshot.
type AdmissionCircuitState struct {
	State                string      `json:"state"`
	Failures             []time.Time `json:"failures,omitempty"`
	OpenedAt             time.Time   `json:"openedAt,omitempty"`
	NextProbeAt          time.Time   `json:"nextProbeAt,omitempty"`
	HalfOpenInFlight     int         `json:"halfOpenInFlight,omitempty"`
	RecoverySuccesses    int         `json:"recoverySuccesses,omitempty"`
	LastTransitionReason string      `json:"lastTransitionReason,omitempty"`
}

// AdmissionRateLimit is a serializable rate-limit window.
type AdmissionRateLimit struct {
	WindowStart time.Time `json:"windowStart"`
	Used        int       `json:"used"`
}

// AdmissionKey builds a stable map key for pool/backend admission state.
func AdmissionKey(pool model.PoolName, backend model.BackendName) string {
	return string(pool) + "/" + string(backend)
}

// IsShared reports whether the store type is multi-replica safe.
func IsShared(storeType string) bool {
	return normalizeType(storeType) == TypePostgres
}

// IsProcessLocal reports whether the store type is single-replica only.
func IsProcessLocal(storeType string) bool {
	switch normalizeType(storeType) {
	case TypeMemory, TypeFile, "":
		return true
	default:
		return false
	}
}

func normalizeType(storeType string) string {
	return strings.ToLower(strings.TrimSpace(storeType))
}

// NewFromConfig constructs a store from broker configuration.
func NewFromConfig(cfg model.StateStoreConfig) (Store, error) {
	switch normalizeType(cfg.Type) {
	case "", TypeMemory:
		return NewMemory(), nil
	case TypeFile:
		// Return an untyped nil on error: returning NewFile's (*File)(nil)
		// directly yields a non-nil Store interface holding a nil pointer.
		s, err := NewFile(cfg.Path)
		if err != nil {
			return nil, err
		}
		return s, nil
	case TypePostgres:
		s, err := NewPostgres(cfg)
		if err != nil {
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unsupported broker.stateStore.type %q", cfg.Type)
	}
}

// IsNil reports whether s is nil or an interface holding a nil pointer.
func IsNil(s Store) bool {
	if s == nil {
		return true
	}
	v := reflect.ValueOf(s)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// AsLeaderElector returns a LeaderElector when the store supports it.
func AsLeaderElector(s Store) LeaderElector {
	if elector, ok := s.(LeaderElector); ok {
		return elector
	}
	return alwaysLeader{}
}

// AsAdmissionStateStore returns shared admission persistence when available.
func AsAdmissionStateStore(s Store) AdmissionStateStore {
	if admission, ok := s.(AdmissionStateStore); ok {
		return admission
	}
	return nil
}

type alwaysLeader struct{}

func (alwaysLeader) TryAcquireLeadership(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}

func (alwaysLeader) ReleaseLeadership(context.Context, string, string) error {
	return nil
}

func isSchedulerAccountedState(state model.AllocationState) bool {
	return state == model.StateReady || state == model.StateReserved || state == model.StateWarm
}

func normalizeTenant(tenant string) string {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return "default"
	}
	return tenant
}

func countActiveLocked(allocations map[string]model.AllocationStatus, pool model.PoolName, backend model.BackendName, excludeID string) int {
	count := 0
	for id, status := range allocations {
		if excludeID != "" && id == excludeID {
			continue
		}
		if status.Pool != pool || status.SelectedBackend != backend {
			continue
		}
		if isSchedulerAccountedState(status.State) {
			count++
		}
	}
	return count
}

func countTenantActiveLocked(allocations map[string]model.AllocationStatus, pool model.PoolName, tenant string, excludeID string) int {
	tenant = normalizeTenant(tenant)
	count := 0
	for id, status := range allocations {
		if excludeID != "" && id == excludeID {
			continue
		}
		if status.Pool != pool {
			continue
		}
		if !isSchedulerAccountedState(status.State) {
			continue
		}
		if normalizeTenant(status.Tenant) == tenant {
			count++
		}
	}
	return count
}

func applyMarkState(status model.AllocationStatus, state model.AllocationState, now time.Time, message string) model.AllocationStatus {
	status.State = state
	if message != "" {
		status.Error = message
	}
	if state == model.StateExpired || state == model.StateQuarantined {
		status.ExpiresAt = now
	}
	return status
}

func countBackendActiveLocked(allocations map[string]model.AllocationStatus, backend model.BackendName, excludeID string) int {
	count := 0
	for id, status := range allocations {
		if excludeID != "" && id == excludeID {
			continue
		}
		if status.SelectedBackend != backend {
			continue
		}
		if isSchedulerAccountedState(status.State) {
			count++
		}
	}
	return count
}

// CapacityLimits defines upper bounds for one reservation. Zero disables a bound.
type CapacityLimits struct {
	Fleet        int
	PoolBackend  int
	Tenant       int
	Backend      int
	Group        int
	GroupMembers []model.BackendName
}

func countFleetActive(allocations map[string]model.AllocationStatus, excludeID string) int {
	count := 0
	for id, status := range allocations {
		if id != excludeID && isSchedulerAccountedState(status.State) {
			count++
		}
	}
	return count
}

func capacityAllowed(allocations map[string]model.AllocationStatus, status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int) error {
	return capacityAllowedGroup(allocations, status, maxRunners, tenantQuota, backendLimit, nil, 0)
}

func capacityAllowedGroup(allocations map[string]model.AllocationStatus, status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int, groupMembers []model.BackendName, groupCap int) error {
	if maxRunners > 0 {
		active := countActiveLocked(allocations, status.Pool, status.SelectedBackend, status.ID)
		if active >= maxRunners {
			return ErrNoCapacity
		}
	}
	if backendLimit > 0 {
		backendActive := countBackendActiveLocked(allocations, status.SelectedBackend, status.ID)
		if backendActive >= backendLimit {
			return ErrNoCapacity
		}
	}
	if tenantQuota > 0 {
		tenantActive := countTenantActiveLocked(allocations, status.Pool, status.Tenant, status.ID)
		if tenantActive >= tenantQuota {
			return ErrNoCapacity
		}
	}
	if groupCap > 0 {
		members := groupMembers
		if len(members) == 0 {
			members = []model.BackendName{status.SelectedBackend}
		}
		total := 0
		for _, member := range members {
			total += countBackendActiveLocked(allocations, member, status.ID)
		}
		if total >= groupCap {
			return ErrNoCapacity
		}
	}
	return nil
}

// isTerminalState reports whether an allocation no longer consumes scheduler
// capacity and is safe to prune after retention.
func isTerminalState(state model.AllocationState) bool {
	switch state {
	case model.StateCompleted, model.StateFailed, model.StateCanceled, model.StateExpired, model.StateQuarantined:
		return true
	default:
		return false
	}
}

// stampFinished records when an allocation first reached a terminal state so
// retention counts from completion rather than from creation. Non-terminal
// states and already-stamped records are returned unchanged.
func stampFinished(status model.AllocationStatus, now time.Time) model.AllocationStatus {
	if !isTerminalState(status.State) || status.FinishedAt != nil {
		return status
	}
	finished := now
	status.FinishedAt = &finished
	return status
}

// allocationAgeAnchor is the timestamp used for retention pruning. Prefer
// FinishedAt, then CreatedAt; fall back to ExpiresAt when neither was recorded
// (legacy records written before FinishedAt existed).
func allocationAgeAnchor(status model.AllocationStatus) time.Time {
	if status.FinishedAt != nil && !status.FinishedAt.IsZero() {
		return *status.FinishedAt
	}
	if !status.CreatedAt.IsZero() {
		return status.CreatedAt
	}
	return status.ExpiresAt
}

// collectPrunableIDs returns terminal allocation IDs older than retention.
func collectPrunableIDs(allocations map[string]model.AllocationStatus, now time.Time, retention time.Duration) []string {
	if retention <= 0 {
		return nil
	}
	cutoff := now.Add(-retention)
	var ids []string
	for id, status := range allocations {
		if !isTerminalState(status.State) {
			continue
		}
		anchor := allocationAgeAnchor(status)
		if anchor.IsZero() || !anchor.After(cutoff) {
			// Zero anchor: treat as immediately prunable once terminal so a
			// corrupt/legacy record cannot pin the file forever.
			ids = append(ids, id)
		}
	}
	return ids
}

// DefaultFileRetention bounds allocations.json growth when operators omit
// stateStore.retention (uecb#201).
const DefaultFileRetention = 24 * time.Hour

// EffectiveRetention returns the prune window for cfg. An explicit Retention
// (including 0) wins; otherwise file stores default to DefaultFileRetention
// and other store types leave pruning disabled.
func EffectiveRetention(cfg model.StateStoreConfig) time.Duration {
	// Negative retention disables pruning (YAML cannot distinguish unset 0 from
	// explicit 0s on a Duration field; file stores therefore default to 24h
	// when Retention is zero).
	if cfg.Retention < 0 {
		return 0
	}
	if cfg.Retention > 0 {
		return cfg.Retention
	}
	if normalizeType(cfg.Type) == TypeFile {
		return DefaultFileRetention
	}
	return 0
}
