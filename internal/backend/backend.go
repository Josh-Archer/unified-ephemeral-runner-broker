package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const MetadataCapabilitiesKey = "capabilities"
const MetadataLaunchModeKey = "launch_mode"

var ErrBackendCapacityExhausted = errors.New("backend capacity exhausted")

type AllocationError struct {
	Err               error
	Reason            error
	CapacityExhausted bool
}

func (e *AllocationError) Error() string {
	return e.Err.Error()
}

func (e *AllocationError) Unwrap() error {
	return e.Err
}

func NewAllocationError(err error, reason error, capacityExhausted bool) error {
	return &AllocationError{
		Err:               err,
		Reason:            reason,
		CapacityExhausted: capacityExhausted,
	}
}

// IsCapacityExhausted reports whether err indicates the provider rejected the
// allocation because it has no free runner slots.
func IsCapacityExhausted(err error) bool {
	if err == nil {
		return false
	}
	var allocErr *AllocationError
	if errors.As(err, &allocErr) && allocErr.CapacityExhausted {
		return true
	}
	return errors.Is(err, ErrBackendCapacityExhausted)
}

// CapacityStatus is the broker-side view of provider-reported capacity.
// It mirrors pkg/adapter.CapacityStatus so built-in backends and SDK adapters
// publish the same counters.
type CapacityStatus struct {
	MaxRunners     int
	ActiveRunners  int
	PendingRunners int
	WarmRunners    int
	// NodeUnavailable is set when the node this backend is pinned to is
	// NotReady, unschedulable, or tainted NoSchedule/NoExecute. The backend then
	// has no usable capacity regardless of its counters, and routing must not
	// pass it through even when the snapshot later goes stale or errors.
	NodeUnavailable string
}

// RestartOccupancyBackend reports real occupied slots for this exact backend.
// Shared provider capacity and synthetic admission denials are not occupancy.
type RestartOccupancyBackend interface {
	RestartOccupancy(context.Context) (int, error)
}

// LiveRunner is a provider runner that still holds a slot, with the identity
// the broker recorded when it provisioned it.
type LiveRunner struct {
	AllocationID  string
	Pool          model.PoolName
	Repository    string
	WorkflowJobID int64
	CreatedAt     time.Time
	Metadata      map[string]string
	// RunnerRunning reports that the runner process itself has started (its
	// container is running). A JIT runner registers with GitHub as soon as it
	// starts, so this proves registration even when no webhook recorded it.
	RunnerRunning bool
}

// InventoryBackend lists live runners so a restarted broker can rebuild
// allocation records it lost, instead of only holding anonymous capacity.
type InventoryBackend interface {
	LiveRunners(ctx context.Context) ([]LiveRunner, error)
}

// FinishedRunner is a provider runner whose process has exited (for a
// Kubernetes pod: phase Succeeded or Failed) while still identified by the
// allocation the broker recorded when provisioning it.
type FinishedRunner struct {
	AllocationID string
	Pool         model.PoolName
	Repository   string
	// Failed reports a runner that exited unsuccessfully.
	Failed      bool
	Metadata    map[string]string
	Diagnostics *FinishedRunnerDiagnostics
}

// FinishedRunnerDiagnostics is a bounded snapshot of provider status before
// cleanup. It intentionally has no arbitrary message, environment or log field.
type FinishedRunnerDiagnostics struct {
	Node                   string
	PodPhase               string
	PodReason              string
	Runner                 RunnerContainerDiagnostics
	Dind                   RunnerContainerDiagnostics
	RequestedWorkflowJobID int64
}

type RunnerContainerDiagnostics struct {
	State       string
	Reason      string
	ImageDigest string
	ExitCode    *int
}

// FinishedRunnerBackend lists runners that have already exited, so the broker
// can release their allocations without waiting for a workflow_job completion
// event (which never arrives when a runner exits before or without a job).
type FinishedRunnerBackend interface {
	FinishedRunners(ctx context.Context) ([]FinishedRunner, error)
}

// UnschedulablePod is a broker-owned runner pod blocked on scheduling or storage.
type UnschedulablePod struct {
	AllocationID   string
	Pool           model.PoolName
	Repository     string
	WorkflowJobID  int64
	Metadata       map[string]string
	StorageFailure bool
}

// UnschedulableReaper deletes broker-owned pods that have stayed
// blocked on scheduling or storage so their allocations can be released and
// the job retried on another backend.
type UnschedulableReaper interface {
	ReapUnschedulablePods(ctx context.Context, now time.Time, timeout time.Duration) ([]UnschedulablePod, error)
}

// RunnerActivityBackend reports whether each allocation's runner is executing
// a job. The map is keyed by allocation ID. A missing ID means unknown.
// true means the runner is busy with a job. false means it is online and not
// busy. A non-nil error means this cycle cannot tell, and the caller must not
// treat those runners as idle.
type RunnerActivityBackend interface {
	RunnerActivity(ctx context.Context, allocations []model.AllocationStatus) (map[string]bool, error)
}

// FreeSlots returns non-negative free runner slots from a capacity snapshot.
func FreeSlots(status CapacityStatus) int {
	used := status.ActiveRunners + status.PendingRunners + status.WarmRunners
	free := status.MaxRunners - used
	if free < 0 {
		return 0
	}
	return free
}

// CapacityJSON is the HTTP capacity feed body used by capacity_url endpoints
// and by native Capacity() implementations that speak the same contract.
// Controllers may also expose free_slots; when set without max_runners the
// broker reconstructs a ceiling. When set alongside max_runners, the broker
// honors the published free slot count by adjusting effective max_runners.
type CapacityJSON struct {
	MaxRunners     int  `json:"max_runners"`
	ActiveRunners  int  `json:"active_runners"`
	PendingRunners int  `json:"pending_runners"`
	WarmRunners    int  `json:"warm_runners"`
	FreeSlots      *int `json:"free_slots"`
}

// CapacityStatusFromJSON maps a capacity feed payload into CapacityStatus,
// reconstructing MaxRunners from free_slots when needed or clamping it to
// honor published free_slots when max_runners is also present.
func CapacityStatusFromJSON(payload CapacityJSON) CapacityStatus {
	status := CapacityStatus{
		MaxRunners:     payload.MaxRunners,
		ActiveRunners:  payload.ActiveRunners,
		PendingRunners: payload.PendingRunners,
		WarmRunners:    payload.WarmRunners,
	}
	if payload.FreeSlots != nil {
		free := *payload.FreeSlots
		if free < 0 {
			free = 0
		}
		used := status.ActiveRunners + status.PendingRunners + status.WarmRunners
		reconstructed := free + used
		if status.MaxRunners <= 0 {
			status.MaxRunners = reconstructed
		} else if reconstructed < status.MaxRunners {
			status.MaxRunners = reconstructed
		}
	}
	return status
}

// MaxResponseBytes caps a backend's 2xx JSON response (dispatch result or
// capacity_url poll). The real payloads are a few hundred bytes. The cap stops
// a misbehaving endpoint from making the broker buffer an unbounded body.
const MaxResponseBytes int64 = 1 << 20

// ErrResponseTooLarge reports a response body that exceeded its byte limit.
var ErrResponseTooLarge = errors.New("response body too large")

// DecodeJSONLimited decodes the first JSON value from at most limit bytes of r.
// A body over limit fails with ErrResponseTooLarge before any decode. An empty
// body returns io.EOF, as json.Decoder does, so callers can keep tolerating
// empty 2xx responses.
func DecodeJSONLimited(r io.Reader, limit int64, v any) error {
	if limit <= 0 {
		limit = MaxResponseBytes
	}
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("%w: exceeds %d bytes", ErrResponseTooLarge, limit)
	}
	return json.NewDecoder(bytes.NewReader(body)).Decode(v)
}

// DecodeCapacityJSON decodes a capacity_url response body into CapacityStatus.
// Bodies larger than MaxResponseBytes are rejected.
func DecodeCapacityJSON(r io.Reader) (CapacityStatus, error) {
	var payload CapacityJSON
	if err := DecodeJSONLimited(r, MaxResponseBytes, &payload); err != nil && err != io.EOF {
		return CapacityStatus{}, err
	}
	return CapacityStatusFromJSON(payload), nil
}

type ProvisionedRunner struct {
	RunnerLabel string
	Metadata    map[string]string
}

type Backend interface {
	Name() model.BackendName
	Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (ProvisionedRunner, error)
}

type CleanupBackend interface {
	Cleanup(ctx context.Context, status model.AllocationStatus) error
}

// CapacityBackend is an optional interface backends implement to publish
// provider-reported live capacity for routing decisions.
type CapacityBackend interface {
	Capacity(ctx context.Context) (CapacityStatus, error)
}

// ActiveCounter reports the number of scheduler-accounted active allocations
// for a pool and backend. This interface is satisfied directly by store.Store.
type ActiveCounter interface {
	CountActive(pool model.PoolName, backend model.BackendName) int
}

// ActiveCountReceiver is an optional interface implemented by backends that can
// receive an authoritative active allocation counter from the broker service.
type ActiveCountReceiver interface {
	SetActiveCounter(counter ActiveCounter)
}

type Registry struct {
	backends map[model.BackendName]Backend
}

func NewRegistry(entries ...Backend) *Registry {
	backends := make(map[model.BackendName]Backend, len(entries))
	for _, entry := range entries {
		backends[entry.Name()] = entry
	}
	return &Registry{backends: backends}
}

func (r *Registry) Get(name model.BackendName) (Backend, bool) {
	backend, ok := r.backends[name]
	return backend, ok
}

// All returns all registered backends sorted deterministically by name.
func (r *Registry) All() []Backend {
	if r == nil {
		return nil
	}
	result := make([]Backend, 0, len(r.backends))
	for _, b := range r.backends {
		result = append(result, b)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name() < result[j].Name()
	})
	return result
}

func DefaultRunnerLabel(name model.BackendName, allocationID string) string {
	sanitized := strings.ReplaceAll(string(name), "-", "")
	return fmt.Sprintf("uecb-%s-%s", sanitized, allocationID)
}

// Well-known platform capability dimensions. Backends advertise these so jobs
// can require non-default runner OS/arch without inventing free-form tags.
//
// Canonical forms:
//   - OS:   os:linux, os:windows, os:macos
//   - Arch: arch:amd64, arch:arm64
//
// Bare aliases (linux, windows, arm64, x64, ...) normalize to the canonical
// forms above so request filters and backend ads stay comparable.
const (
	CapabilityOSLinux   = "os:linux"
	CapabilityOSWindows = "os:windows"
	CapabilityOSMacOS   = "os:macos"
	CapabilityArchAMD64 = "arch:amd64"
	CapabilityArchARM64 = "arch:arm64"
)

// platformCapabilityAliases maps accepted shorthand tags to canonical
// os:/arch: dimensions. Keys must be lowercase.
var platformCapabilityAliases = map[string]string{
	"linux":   CapabilityOSLinux,
	"windows": CapabilityOSWindows,
	"macos":   CapabilityOSMacOS,
	"darwin":  CapabilityOSMacOS,
	"amd64":   CapabilityArchAMD64,
	"x64":     CapabilityArchAMD64,
	"x86_64":  CapabilityArchAMD64,
	"arm64":   CapabilityArchARM64,
	"aarch64": CapabilityArchARM64,
}

// CanonicalCapability lowercases, trims, and expands well-known OS/arch aliases
// to their os:/arch: forms. Unknown tags pass through unchanged (after lowercasing).
func CanonicalCapability(value string) string {
	capability := strings.ToLower(strings.TrimSpace(value))
	if capability == "" {
		return ""
	}
	if canonical, ok := platformCapabilityAliases[capability]; ok {
		return canonical
	}
	return capability
}

func NormalizeCapabilities(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		capability := CanonicalCapability(value)
		if capability == "" {
			continue
		}
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		normalized = append(normalized, capability)
	}

	if len(normalized) == 0 {
		return nil
	}

	sort.Strings(normalized)
	return normalized
}

func CapabilitySet(values []string) map[string]struct{} {
	normalized := NormalizeCapabilities(values)
	if len(normalized) == 0 {
		return nil
	}

	result := make(map[string]struct{}, len(normalized))
	for _, value := range normalized {
		result[value] = struct{}{}
	}
	return result
}

func WithCapabilitiesMetadata(cfg model.BackendConfig, metadata map[string]string) map[string]string {
	capabilities := NormalizeCapabilities(cfg.Capabilities)
	if metadata == nil && len(capabilities) == 0 {
		return nil
	}

	result := make(map[string]string, len(metadata)+1)
	for key, value := range metadata {
		result[key] = value
	}

	if len(capabilities) == 0 {
		delete(result, MetadataCapabilitiesKey)
		return result
	}

	result[MetadataCapabilitiesKey] = strings.Join(capabilities, ",")
	return result
}
