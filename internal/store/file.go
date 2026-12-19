package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// File is the single-replica state store. It used to marshal every allocation,
// the admission document, and leader leases into one JSON file on every
// mutation. A queued-CI retry then rewrote that whole snapshot,
// about 0.7 MB per save and several saves a second. Records are now separate
// files so a change rewrites only the record that changed, and an identical
// save does not touch the disk.
//
// Layout, next to the configured path (usually allocations.json):
//
//	allocations/<id>.json   one allocation
//	admission.json          circuit, rate-limit, and budget counters
//	leader.json             background-leader leases
//	state-layout-v2         present once the directory is authoritative
//
// A directory without the marker is still the legacy single-document snapshot.
// The first successful mutation imports it, fsyncs the records, writes the
// marker, and removes the snapshot. Restart loads the records, so pending
// demand and in-flight allocations survive. Provider inventory rebuild does
// not replace that: it only recreates runners the backend can still list.
type File struct {
	mu          sync.RWMutex
	path        string
	allocations map[string]model.AllocationStatus
	hosted      map[string]HostedHold
	admission   AdmissionStateDocument
	leader      map[string]leaderLeaseSnapshot

	migrated       bool
	recordBytes    map[string][]byte
	admissionBytes []byte
	leaderBytes    []byte
	writes         int64
	bytesWritten   int64
}

type fileSnapshot struct {
	Allocations map[string]model.AllocationStatus `json:"allocations"`
	Admission   AdmissionStateDocument            `json:"admission,omitempty"`
	Leader      map[string]leaderLeaseSnapshot    `json:"leader,omitempty"`
}

type leaderLeaseSnapshot struct {
	Holder    string    `json:"holder"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func NewFile(path string) (*File, error) {
	if path == "" {
		return nil, fmt.Errorf("broker.stateStore.path is required when type is file")
	}
	store := &File{
		path:        path,
		allocations: map[string]model.AllocationStatus{},
		hosted:      map[string]HostedHold{},
		admission: AdmissionStateDocument{
			Circuits: map[string]AdmissionCircuitState{},
			Limits:   map[string]AdmissionRateLimit{},
			Budgets:  map[string]AdmissionBudgetState{},
		},
		leader:      map[string]leaderLeaseSnapshot{},
		recordBytes: map[string][]byte{},
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	if err := store.loadHostedHolds(); err != nil {
		return nil, err
	}
	return store, nil
}

// DurabilityStats reports payload writes since the store was opened and the
// number of bytes in those payloads. Identical saves and record deletes are
// not counted. Tests use this to show queue ticks do not rewrite every record.
func (f *File) DurabilityStats() (writes int64, bytes int64) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.writes, f.bytesWritten
}

func (f *File) Save(status model.AllocationStatus) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := validateAllocationID(status.ID); err != nil {
		return err
	}
	prev, ok := f.allocations[status.ID]
	f.allocations[status.ID] = stampFinished(status, time.Now()).Clone()
	if err := f.persistAllocationLocked(status.ID); err != nil {
		if ok {
			f.allocations[status.ID] = prev
		} else {
			delete(f.allocations, status.ID)
		}
		return err
	}
	return nil
}

func (f *File) Delete(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev, ok := f.allocations[id]
	if !ok {
		return nil
	}
	delete(f.allocations, id)
	if err := f.deleteAllocationLocked(id); err != nil {
		f.allocations[id] = prev
		return err
	}
	return nil
}

func (f *File) Get(id string) (model.AllocationStatus, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	status, ok := f.allocations[id]
	return status.Clone(), ok
}

func (f *File) List() []model.AllocationStatus {
	f.mu.RLock()
	defer f.mu.RUnlock()

	result := make([]model.AllocationStatus, 0, len(f.allocations))
	for _, status := range f.allocations {
		result = append(result, status.Clone())
	}
	return result
}

func (f *File) MarkState(id string, state model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := f.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		*current = applyMarkState(*current, state, now, message)
		return true
	})
	return status, saved
}

func (f *File) CompareAndMarkState(id string, expectedFrom model.AllocationState, to model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := f.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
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

func (f *File) SaveIfState(status model.AllocationStatus, expectedFrom model.AllocationState) (bool, error) {
	_, saved, err := f.UpdateAllocation(status.ID, func(current *model.AllocationStatus) bool {
		if current.State != expectedFrom {
			return false
		}
		*current = status
		return true
	})
	return saved, err
}

func (f *File) UpdateAllocation(id string, update func(*model.AllocationStatus) bool) (model.AllocationStatus, bool, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	current, ok := f.allocations[id]
	if !ok {
		return model.AllocationStatus{}, false, nil
	}
	status := current.Clone()
	if !update(&status) {
		return current.Clone(), false, nil
	}
	status = stampFinished(status, time.Now())
	f.allocations[id] = status.Clone()

	if err := f.persistAllocationLocked(id); err != nil {
		f.allocations[id] = current
		return model.AllocationStatus{}, false, err
	}
	return status, true, nil
}

func (f *File) SaveIfCapacity(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int) error {
	return f.SaveIfCapacityGroup(status, maxRunners, tenantQuota, backendLimit, nil, 0)
}

func (f *File) SaveIfCapacityGroup(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int, groupMembers []model.BackendName, groupCap int) error {
	return f.SaveWithCapacityLimits(status, CapacityLimits{
		PoolBackend: maxRunners, Tenant: tenantQuota, Backend: backendLimit, Group: groupCap, GroupMembers: groupMembers,
	})
}

func (f *File) SaveWithCapacityLimits(status model.AllocationStatus, limits CapacityLimits) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := validateAllocationID(status.ID); err != nil {
		return err
	}
	if limits.Fleet > 0 && countFleetActive(f.allocations, status.ID)+countActiveHolds(f.hosted, time.Now()) >= limits.Fleet {
		return ErrNoCapacity
	}
	if err := capacityAllowedGroup(f.allocations, status, limits.PoolBackend, limits.Tenant, limits.Backend, limits.GroupMembers, limits.Group); err != nil {
		return err
	}
	prev, ok := f.allocations[status.ID]
	f.allocations[status.ID] = stampFinished(status, time.Now()).Clone()
	if err := f.persistAllocationLocked(status.ID); err != nil {
		if ok {
			f.allocations[status.ID] = prev
		} else {
			delete(f.allocations, status.ID)
		}
		return err
	}
	return nil
}

func (f *File) CountFleetActive() (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return countFleetActive(f.allocations, "") + countActiveHolds(f.hosted, time.Now()), nil
}

func (f *File) hostedHoldsPath() string {
	return filepath.Join(filepath.Dir(f.path), "hosted-holds.json")
}

func (f *File) loadHostedHolds() error {
	data, err := os.ReadFile(f.hostedHoldsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read hosted holds: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var holds map[string]HostedHold
	if err := json.Unmarshal(data, &holds); err != nil {
		return fmt.Errorf("decode hosted holds: %w", err)
	}
	if holds != nil {
		f.hosted = holds
	}
	return nil
}

// persistHostedHoldsLocked writes the holds document beside the allocation
// records. It is separate from them so a hold never triggers the legacy
// snapshot import and a record rewrite never touches it.
func (f *File) persistHostedHoldsLocked() error {
	data, err := json.Marshal(f.hosted)
	if err != nil {
		return fmt.Errorf("encode hosted holds: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(f.hostedHoldsPath()), 0o755); err != nil {
		return fmt.Errorf("create state store directory: %w", err)
	}
	return writeFileAtomic(f.hostedHoldsPath(), data, 0o600)
}

func (f *File) HoldHostedJob(hold HostedHold) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if hold.Key == "" {
		hold.Key = HostedHoldKey(hold.Repository, hold.JobID)
	}
	pruneHolds(f.hosted, time.Now())
	if _, ok := f.hosted[hold.Key]; ok {
		return false, nil
	}
	f.hosted[hold.Key] = hold
	if err := f.persistHostedHoldsLocked(); err != nil {
		delete(f.hosted, hold.Key)
		return false, err
	}
	return true, nil
}

func (f *File) ReleaseHostedJob(repository string, jobID int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := HostedHoldKey(repository, jobID)
	prev, ok := f.hosted[key]
	if !ok {
		return false, nil
	}
	delete(f.hosted, key)
	if err := f.persistHostedHoldsLocked(); err != nil {
		f.hosted[key] = prev
		return false, err
	}
	return true, nil
}

func (f *File) ListHostedHolds() ([]HostedHold, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return activeHolds(f.hosted, time.Now()), nil
}

func (f *File) CountActive(pool model.PoolName, backend model.BackendName) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return countActiveLocked(f.allocations, pool, backend, "")
}

func (f *File) CountBackendActive(backend model.BackendName) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return countBackendActiveLocked(f.allocations, backend, "")
}

func (f *File) CountTenantActive(pool model.PoolName, tenant string) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return countTenantActiveLocked(f.allocations, pool, tenant, "")
}

func (f *File) PruneTerminal(now time.Time, retention time.Duration) (int, error) {
	if retention <= 0 {
		return 0, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := collectPrunableIDs(f.allocations, now, retention)
	if len(ids) == 0 {
		return 0, nil
	}
	prev := make(map[string]model.AllocationStatus, len(ids))
	for _, id := range ids {
		prev[id] = f.allocations[id]
		delete(f.allocations, id)
	}
	if err := f.deleteAllocationsLocked(ids, prev); err != nil {
		for id, status := range prev {
			f.allocations[id] = status
		}
		return 0, err
	}
	return len(ids), nil
}

func (f *File) Ping(context.Context) error { return nil }

func (f *File) Close() error { return nil }

func (f *File) TryAcquireLeadership(_ context.Context, name, identity string, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	now := time.Now()
	// Reload so multiple processes sharing a volume observe the same lease.
	if err := f.reloadLeaderLocked(); err != nil {
		return false, err
	}
	lease, ok := f.leader[name]
	if ok && lease.ExpiresAt.After(now) && lease.Holder != identity {
		return false, nil
	}
	if f.leader == nil {
		f.leader = map[string]leaderLeaseSnapshot{}
	}
	f.leader[name] = leaderLeaseSnapshot{Holder: identity, ExpiresAt: now.Add(ttl)}
	if err := f.persistLeaderLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (f *File) ReleaseLeadership(_ context.Context, name, identity string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.reloadLeaderLocked(); err != nil {
		return err
	}
	lease, ok := f.leader[name]
	if !ok || lease.Holder != identity {
		return nil
	}
	delete(f.leader, name)
	return f.persistLeaderLocked()
}

func (f *File) LoadAdmissionState(context.Context) (AdmissionStateDocument, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return cloneAdmission(f.admission), nil
}

func (f *File) SaveAdmissionState(_ context.Context, doc AdmissionStateDocument) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admission = cloneAdmission(doc)
	return f.persistAdmissionLocked()
}

func (f *File) load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadLocked()
}

func (f *File) loadLocked() error {
	_, err := os.Stat(f.markerPath())
	if err == nil {
		return f.loadRecordsLocked()
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("stat state layout marker: %w", err)
	}
	return f.loadLegacyLocked()
}

func (f *File) loadLegacyLocked() error {
	data, err := os.ReadFile(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read state store %s: %w", f.path, err)
	}
	if len(data) == 0 {
		return nil
	}
	var snapshot fileSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("decode state store %s: %w", f.path, err)
	}
	if snapshot.Allocations != nil {
		f.allocations = snapshot.Allocations
	}
	if snapshot.Admission.Circuits != nil || snapshot.Admission.Limits != nil || snapshot.Admission.Budgets != nil {
		f.admission = cloneAdmission(snapshot.Admission)
	}
	if snapshot.Leader != nil {
		f.leader = snapshot.Leader
	}
	f.migrated = false
	return nil
}

func (f *File) loadRecordsLocked() error {
	entries, err := os.ReadDir(f.recordsDir())
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read allocation records: %w", err)
	}
	allocations := map[string]model.AllocationStatus{}
	recordBytes := map[string][]byte{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if err := validateAllocationID(id); err != nil {
			return fmt.Errorf("allocation record name %q: %w", name, err)
		}
		path := filepath.Join(f.recordsDir(), name)
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read allocation record %s: %w", id, err)
		}
		var status model.AllocationStatus
		if err := json.Unmarshal(data, &status); err != nil {
			return fmt.Errorf("decode allocation record %s: %w", id, err)
		}
		if status.ID == "" {
			status.ID = id
		}
		if status.ID != id {
			return fmt.Errorf("allocation record %s has id %s", id, status.ID)
		}
		canonical, err := json.Marshal(status)
		if err != nil {
			return fmt.Errorf("encode allocation record %s: %w", id, err)
		}
		allocations[id] = status
		recordBytes[id] = canonical
	}
	f.allocations = allocations
	f.recordBytes = recordBytes
	if err := f.readAdmissionFileLocked(); err != nil {
		return err
	}
	if err := f.readLeaderFileLocked(); err != nil {
		return err
	}
	f.migrated = true
	// The legacy snapshot is stale once the marker exists. Drop it so the
	// volume does not keep both copies. A failed remove is healed on the
	// next open; the records stay authoritative.
	if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
		return nil
	}
	return nil
}

func (f *File) recordsDir() string {
	return filepath.Join(filepath.Dir(f.path), "allocations")
}

func (f *File) markerPath() string {
	return filepath.Join(filepath.Dir(f.path), "state-layout-v2")
}

func (f *File) admissionPath() string {
	return filepath.Join(filepath.Dir(f.path), "admission.json")
}

func (f *File) leaderPath() string {
	return filepath.Join(filepath.Dir(f.path), "leader.json")
}

// allocationRecordPath is the durable file for one allocation. Tests block
// path+".tmp" to simulate a crash mid-write.
func (f *File) allocationRecordPath(id string) (string, error) {
	if err := validateAllocationID(id); err != nil {
		return "", err
	}
	return filepath.Join(f.recordsDir(), id+".json"), nil
}

func validateAllocationID(id string) error {
	if id == "" || len(id) > 200 || id == "." || id == ".." {
		return fmt.Errorf("allocation id %q cannot be stored as a record name", id)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("allocation id %q cannot be stored as a record name", id)
		}
	}
	return nil
}

func (f *File) persistAllocationLocked(id string) error {
	if err := f.ensureMigratedLocked(); err != nil {
		return err
	}
	return f.writeAllocationLocked(id)
}

func (f *File) persistAdmissionLocked() error {
	if err := f.ensureMigratedLocked(); err != nil {
		return err
	}
	return f.writeAdmissionFileLocked()
}

func (f *File) persistLeaderLocked() error {
	if err := f.ensureMigratedLocked(); err != nil {
		return err
	}
	return f.writeLeaderFileLocked()
}

func (f *File) deleteAllocationLocked(id string) error {
	if err := f.ensureMigratedLocked(); err != nil {
		return err
	}
	return f.removeAllocationFileLocked(id)
}

func (f *File) deleteAllocationsLocked(ids []string, prev map[string]model.AllocationStatus) error {
	if err := f.ensureMigratedLocked(); err != nil {
		return err
	}
	var removed []string
	for _, id := range ids {
		if err := f.removeAllocationFileLocked(id); err != nil {
			for _, rid := range removed {
				f.allocations[rid] = prev[rid]
				_ = f.writeAllocationLocked(rid)
				delete(f.allocations, rid)
			}
			return err
		}
		removed = append(removed, id)
	}
	return nil
}

// ensureMigratedLocked imports a legacy snapshot once. The marker is written
// only after every current record is durable, so a crash mid-import reloads
// the snapshot and ignores the partial directory.
func (f *File) ensureMigratedLocked() error {
	if f.migrated {
		return nil
	}
	if err := os.MkdirAll(f.recordsDir(), 0o755); err != nil {
		return fmt.Errorf("create allocation record directory: %w", err)
	}
	for id := range f.allocations {
		if err := f.writeAllocationLocked(id); err != nil {
			return err
		}
	}
	if err := f.removeUnknownRecordsLocked(); err != nil {
		return err
	}
	if err := f.writeAdmissionFileLocked(); err != nil {
		return err
	}
	if err := f.writeLeaderFileLocked(); err != nil {
		return err
	}
	if err := f.writeAtomic(f.markerPath(), []byte("v2\n")); err != nil {
		return err
	}
	f.migrated = true
	if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
		// Marker is durable. Startup removes the snapshot if this fails.
		return nil
	}
	return nil
}

func (f *File) writeAllocationLocked(id string) error {
	status, ok := f.allocations[id]
	if !ok {
		return fmt.Errorf("allocation %s is not in memory", id)
	}
	if status.ID == "" {
		status.ID = id
		f.allocations[id] = status
	}
	if err := validateAllocationID(status.ID); err != nil {
		return err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("encode allocation %s: %w", id, err)
	}
	if bytes.Equal(data, f.recordBytes[id]) {
		return nil
	}
	path, err := f.allocationRecordPath(status.ID)
	if err != nil {
		return err
	}
	if err := f.writeAtomic(path, data); err != nil {
		return err
	}
	if f.recordBytes == nil {
		f.recordBytes = map[string][]byte{}
	}
	f.recordBytes[id] = append([]byte(nil), data...)
	return nil
}

func (f *File) removeAllocationFileLocked(id string) error {
	path, err := f.allocationRecordPath(id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove allocation record %s: %w", id, err)
	}
	delete(f.recordBytes, id)
	return fsyncDir(f.recordsDir())
}

func (f *File) removeUnknownRecordsLocked() error {
	entries, err := os.ReadDir(f.recordsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read allocation records: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if _, ok := f.allocations[id]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(f.recordsDir(), name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale allocation record %s: %w", name, err)
		}
	}
	return fsyncDir(f.recordsDir())
}

func (f *File) writeAdmissionFileLocked() error {
	doc := cloneAdmission(f.admission)
	f.admission = doc
	data, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode admission state: %w", err)
	}
	if bytes.Equal(data, f.admissionBytes) {
		return nil
	}
	if err := f.writeAtomic(f.admissionPath(), data); err != nil {
		return err
	}
	f.admissionBytes = append([]byte(nil), data...)
	return nil
}

func (f *File) writeLeaderFileLocked() error {
	if f.leader == nil {
		f.leader = map[string]leaderLeaseSnapshot{}
	}
	data, err := json.Marshal(f.leader)
	if err != nil {
		return fmt.Errorf("encode leader leases: %w", err)
	}
	if bytes.Equal(data, f.leaderBytes) {
		return nil
	}
	if err := f.writeAtomic(f.leaderPath(), data); err != nil {
		return err
	}
	f.leaderBytes = append([]byte(nil), data...)
	return nil
}

func (f *File) readAdmissionFileLocked() error {
	data, err := os.ReadFile(f.admissionPath())
	if err != nil {
		if os.IsNotExist(err) {
			f.admissionBytes = nil
			return nil
		}
		return fmt.Errorf("read admission state: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	var doc AdmissionStateDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("decode admission state: %w", err)
	}
	f.admission = cloneAdmission(doc)
	canonical, err := json.Marshal(f.admission)
	if err != nil {
		return fmt.Errorf("encode admission state: %w", err)
	}
	f.admissionBytes = canonical
	return nil
}

func (f *File) readLeaderFileLocked() error {
	data, err := os.ReadFile(f.leaderPath())
	if err != nil {
		if os.IsNotExist(err) {
			f.leader = map[string]leaderLeaseSnapshot{}
			f.leaderBytes = nil
			return nil
		}
		return fmt.Errorf("read leader leases: %w", err)
	}
	if len(data) == 0 {
		f.leader = map[string]leaderLeaseSnapshot{}
		return nil
	}
	var leader map[string]leaderLeaseSnapshot
	if err := json.Unmarshal(data, &leader); err != nil {
		return fmt.Errorf("decode leader leases: %w", err)
	}
	if leader == nil {
		leader = map[string]leaderLeaseSnapshot{}
	}
	f.leader = leader
	canonical, err := json.Marshal(leader)
	if err != nil {
		return fmt.Errorf("encode leader leases: %w", err)
	}
	f.leaderBytes = canonical
	return nil
}

func (f *File) reloadLeaderLocked() error {
	if f.migrated {
		return f.readLeaderFileLocked()
	}
	data, err := os.ReadFile(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read state store %s: %w", f.path, err)
	}
	if len(data) == 0 {
		return nil
	}
	var snapshot fileSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("decode state store %s: %w", f.path, err)
	}
	if snapshot.Leader != nil {
		f.leader = snapshot.Leader
		f.leaderBytes = nil
	}
	return nil
}

func (f *File) writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create state store directory: %w", err)
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return err
	}
	f.writes++
	f.bytesWritten += int64(len(data))
	return nil
}

func fsyncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open state store directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync state store directory: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with data so a crash leaves either the old or
// the new contents, never a truncated or zero-filled file: write
// a temp file in the same directory, fsync it, rename it over path, then fsync
// the directory so the rename itself is durable.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmpName := path + ".tmp"
	tmp, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create state store temp file: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write state store: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod state store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync state store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close state store: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace state store: %w", err)
	}
	committed = true
	if err := fsyncDir(dir); err != nil {
		return err
	}
	return nil
}
