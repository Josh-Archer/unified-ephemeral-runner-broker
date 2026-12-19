package store

import (
	"context"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type Memory struct {
	mu          sync.RWMutex
	allocations map[string]model.AllocationStatus
	hosted      map[string]HostedHold
	admission   AdmissionStateDocument
	leader      map[string]leaderLease
	inbox       memoryInbox
}

type leaderLease struct {
	holder    string
	expiresAt time.Time
}

func NewMemory() *Memory {
	return &Memory{
		allocations: map[string]model.AllocationStatus{},
		hosted:      map[string]HostedHold{},
		admission: AdmissionStateDocument{
			Circuits: map[string]AdmissionCircuitState{},
			Limits:   map[string]AdmissionRateLimit{},
			Budgets:  map[string]AdmissionBudgetState{},
		},
		leader: map[string]leaderLease{},
	}
}

func (m *Memory) Save(status model.AllocationStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allocations[status.ID] = stampFinished(status, time.Now()).Clone()
	return nil
}

func (m *Memory) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.allocations, id)
	return nil
}

func (m *Memory) Get(id string) (model.AllocationStatus, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	status, ok := m.allocations[id]
	return status.Clone(), ok
}

func (m *Memory) List() []model.AllocationStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]model.AllocationStatus, 0, len(m.allocations))
	for _, status := range m.allocations {
		result = append(result, status.Clone())
	}
	return result
}

func (m *Memory) MarkState(id string, state model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := m.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		*current = applyMarkState(*current, state, now, message)
		return true
	})
	return status, saved
}

func (m *Memory) CompareAndMarkState(id string, expectedFrom model.AllocationState, to model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := m.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		if current.State != expectedFrom {
			return false
		}
		*current = applyMarkState(*current, to, now, message)
		return true
	})
	if !saved {
		return model.AllocationStatus{}, false
	}
	return status, true
}

func (m *Memory) SaveIfState(status model.AllocationStatus, expectedFrom model.AllocationState) (bool, error) {
	_, saved, err := m.UpdateAllocation(status.ID, func(current *model.AllocationStatus) bool {
		if current.State != expectedFrom {
			return false
		}
		*current = status
		return true
	})
	return saved, err
}

func (m *Memory) UpdateAllocation(id string, update func(*model.AllocationStatus) bool) (model.AllocationStatus, bool, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	current, ok := m.allocations[id]
	if !ok {
		return model.AllocationStatus{}, false, nil
	}
	status := current.Clone()
	if !update(&status) {
		return current.Clone(), false, nil
	}
	status = stampFinished(status, time.Now())
	m.allocations[id] = status.Clone()
	return status, true, nil
}

func (m *Memory) SaveIfCapacity(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int) error {
	return m.SaveIfCapacityGroup(status, maxRunners, tenantQuota, backendLimit, nil, 0)
}

func (m *Memory) SaveIfCapacityGroup(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int, groupMembers []model.BackendName, groupCap int) error {
	return m.SaveWithCapacityLimits(status, CapacityLimits{
		PoolBackend: maxRunners, Tenant: tenantQuota, Backend: backendLimit, Group: groupCap, GroupMembers: groupMembers,
	})
}

func (m *Memory) SaveWithCapacityLimits(status model.AllocationStatus, limits CapacityLimits) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limits.Fleet > 0 && countFleetActive(m.allocations, status.ID)+countActiveHolds(m.hosted, time.Now()) >= limits.Fleet {
		return ErrNoCapacity
	}
	if err := capacityAllowedGroup(m.allocations, status, limits.PoolBackend, limits.Tenant, limits.Backend, limits.GroupMembers, limits.Group); err != nil {
		return err
	}
	m.allocations[status.ID] = stampFinished(status, time.Now()).Clone()
	return nil
}

func (m *Memory) CountFleetActive() (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return countFleetActive(m.allocations, "") + countActiveHolds(m.hosted, time.Now()), nil
}

func (m *Memory) HoldHostedJob(hold HostedHold) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if hold.Key == "" {
		hold.Key = HostedHoldKey(hold.Repository, hold.JobID)
	}
	pruneHolds(m.hosted, time.Now())
	if _, ok := m.hosted[hold.Key]; ok {
		return false, nil
	}
	m.hosted[hold.Key] = hold
	return true, nil
}

func (m *Memory) ReleaseHostedJob(repository string, jobID int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := HostedHoldKey(repository, jobID)
	_, ok := m.hosted[key]
	delete(m.hosted, key)
	return ok, nil
}

func (m *Memory) ListHostedHolds() ([]HostedHold, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return activeHolds(m.hosted, time.Now()), nil
}

func (m *Memory) CountActive(pool model.PoolName, backend model.BackendName) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return countActiveLocked(m.allocations, pool, backend, "")
}

func (m *Memory) CountBackendActive(backend model.BackendName) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return countBackendActiveLocked(m.allocations, backend, "")
}

func (m *Memory) CountTenantActive(pool model.PoolName, tenant string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return countTenantActiveLocked(m.allocations, pool, tenant, "")
}

func (m *Memory) PruneTerminal(now time.Time, retention time.Duration) (int, error) {
	if retention <= 0 {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := collectPrunableIDs(m.allocations, now, retention)
	for _, id := range ids {
		delete(m.allocations, id)
	}
	return len(ids), nil
}

func (m *Memory) Ping(context.Context) error { return nil }

func (m *Memory) Close() error { return nil }

func (m *Memory) TryAcquireLeadership(_ context.Context, name, identity string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	now := time.Now()
	lease, ok := m.leader[name]
	if ok && lease.expiresAt.After(now) && lease.holder != identity {
		return false, nil
	}
	m.leader[name] = leaderLease{holder: identity, expiresAt: now.Add(ttl)}
	return true, nil
}

func (m *Memory) ReleaseLeadership(_ context.Context, name, identity string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leader[name]
	if !ok || lease.holder != identity {
		return nil
	}
	delete(m.leader, name)
	return nil
}

func (m *Memory) LoadAdmissionState(context.Context) (AdmissionStateDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneAdmission(m.admission), nil
}

func (m *Memory) SaveAdmissionState(_ context.Context, doc AdmissionStateDocument) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admission = cloneAdmission(doc)
	return nil
}

func cloneAdmission(doc AdmissionStateDocument) AdmissionStateDocument {
	out := AdmissionStateDocument{
		Circuits: map[string]AdmissionCircuitState{},
		Limits:   map[string]AdmissionRateLimit{},
		Budgets:  map[string]AdmissionBudgetState{},
	}
	for k, v := range doc.Circuits {
		cp := v
		if len(v.Failures) > 0 {
			cp.Failures = append([]time.Time(nil), v.Failures...)
		}
		out.Circuits[k] = cp
	}
	for k, v := range doc.Limits {
		out.Limits[k] = v
	}
	for k, v := range doc.Budgets {
		out.Budgets[k] = v
	}
	return out
}
