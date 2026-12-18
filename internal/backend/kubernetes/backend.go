// Package kubernetes launches one ephemeral GitHub Actions runner pod per
// allocation in the broker's cluster. The broker registers the runner itself
// (a single-use just-in-time config on the scope the allocation resolves to)
// and the pod only receives that config, never the broker's GitHub token. With
// github.scope.type owner one pool serves every repository.
package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	defaultRunnerContainer = "runner"
	defaultRunnerImage     = "ghcr.io/actions/actions-runner:latest"
	defaultRunnerCommand   = "/home/runner/run.sh"
	defaultDeadlineGrace   = 10 * time.Minute

	// envJITConfig is read by the actions runner as its --jitconfig argument.
	envJITConfig = "ACTIONS_RUNNER_INPUT_JITCONFIG"

	metadataRunnerID = "github_runner_id"

	labelManagedBy    = "app.kubernetes.io/managed-by"
	labelManagedByVal = "unified-ephemeral-runner-broker"
	labelBackend      = "uecb.josh-archer.dev/backend"
	labelAllocation   = "uecb.josh-archer.dev/allocation-id"
	labelPool         = "uecb.josh-archer.dev/pool"

	annotationRepository   = "uecb.josh-archer.dev/repository"
	annotationAllocationID = "uecb.josh-archer.dev/allocation-id"
	annotationRunnerID     = "uecb.josh-archer.dev/github-runner-id"
	annotationWorkflowJob  = "uecb.josh-archer.dev/workflow-job-id"
	annotationSizeClass    = "uecb.josh-archer.dev/size-class"
	annotationLaunchMode   = "uecb.josh-archer.dev/launch-mode"

	labelSizeClass = "uecb.josh-archer.dev/size-class"

	// dindContainerName is the sidecar the size class's dind resources apply to,
	// whether it is a regular container or a native sidecar init container.
	dindContainerName = "dind"
)

// API is the subset of runtime.KubernetesAPI the backend uses.
type API interface {
	Namespace() string
	Do(ctx context.Context, method, path string, body any) (int, []byte, error)
}

// Registrar registers and removes runners on GitHub with the broker's token.
type Registrar interface {
	GenerateJITConfig(ctx context.Context, scope model.GitHubScope, runnerGroup, name string, labels []string) (github.JITConfig, error)
	DeleteRunner(ctx context.Context, scope model.GitHubScope, runnerID int64) error
}

type Backend struct {
	name      model.BackendName
	cfg       model.BrokerConfig
	api       API
	registrar Registrar

	storageMu      sync.Mutex
	storageRetryAt time.Time
	storageProbe   string
}

// New returns the backend. api may be nil when the broker runs outside
// Kubernetes; Provision then fails and Capacity reports an error.
func New(cfg model.BrokerConfig, api API, registrar Registrar) *Backend {
	return NewNamed(cfg, api, registrar, model.BackendKubernetes)
}

// NewNamed isolates one Kubernetes target by its configuration key and pod labels.
func NewNamed(cfg model.BrokerConfig, api API, registrar Registrar, name model.BackendName) *Backend {
	return &Backend{name: name, cfg: cfg, api: api, registrar: registrar}
}

func (b *Backend) Name() model.BackendName {
	return b.name
}

func (b *Backend) Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	if b.api == nil {
		return backend.ProvisionedRunner{}, backend.NewAllocationError(fmt.Errorf("backend %s needs the broker to run in Kubernetes", b.name), backend.ErrBackendCapacityExhausted, true)
	}
	pool, ok := b.pool(allocation.Pool)
	if !ok {
		return backend.ProvisionedRunner{}, fmt.Errorf("backend %s is not configured for pool %s", b.name, allocation.Pool)
	}
	backendCfg := pool.Backends[b.name]
	if b.storageUnavailable(time.Now()) {
		return backend.ProvisionedRunner{}, backend.NewAllocationError(
			fmt.Errorf("backend %s runner PVC provisioning unavailable", b.name), backend.ErrBackendCapacityExhausted, true)
	}
	if backendCfg.Kubernetes != nil && backendCfg.Kubernetes.NodeGuard != nil {
		capacity, err := b.Capacity(ctx)
		if err != nil || backend.FreeSlots(capacity) == 0 {
			if err == nil {
				err = fmt.Errorf("guarded target %s is unavailable or has no free runner slots", b.name)
			}
			return backend.ProvisionedRunner{}, backend.NewAllocationError(err, backend.ErrBackendCapacityExhausted, true)
		}
	} else if backendCfg.Kubernetes != nil {
		if nodes := pinnedNodeNames(backendCfg.Kubernetes.PodSpec); len(nodes) > 0 {
			// A pod pinned to a cordoned or NotReady node would sit Pending
			// instead of falling back to the next backend; fail fast so the
			// pool tries another backend.
			if err := b.checkPinnedNodes(ctx, nodes); err != nil {
				return backend.ProvisionedRunner{}, backend.NewAllocationError(fmt.Errorf("pinned nodes %s for %s: %w", strings.Join(nodes, ","), b.name, err), backend.ErrBackendCapacityExhausted, true)
			}
		}
	}

	selection, err := model.ResolveSizeClass(sizeClassLabels(request, allocation), b.cfg.Broker.SizeClasses)
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}

	scope, err := b.cfg.GitHub.Scope.ForRepository(allocation.TargetRepository())
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}
	targetURL, err := scope.TargetURL()
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}

	if b.registrar == nil {
		return backend.ProvisionedRunner{}, fmt.Errorf("backend %s needs a GitHub client to register runners", b.name)
	}
	if !b.admitStorageProbe(b.namespace(backendCfg)+"/"+podName(allocation.ID), time.Now()) {
		return backend.ProvisionedRunner{}, backend.NewAllocationError(
			fmt.Errorf("backend %s runner PVC provisioning unavailable", b.name), backend.ErrBackendCapacityExhausted, true)
	}

	runnerLabel := backend.DefaultRunnerLabel(b.name, allocation.ID)
	timeout := request.JobTimeout
	if timeout <= 0 {
		timeout = b.cfg.Broker.DefaultJobTimeout
	}
	labels := runnerLabels(pool.Labels, allocation.RequestedLabels, runnerLabel)
	jit, err := b.registrar.GenerateJITConfig(ctx, scope, scope.RunnerGroup(pool.Name), runnerLabel, labels)
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}
	// The registration is useless without its pod, so remove it on any failure.
	created := false
	defer func() {
		if !created {
			_ = b.registrar.DeleteRunner(context.WithoutCancel(ctx), scope, jit.RunnerID)
		}
	}()

	pod, err := b.buildPod(pool, backendCfg, allocation, jit.Encoded, timeout, selection)
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}

	// Record the full allocation identity on the pod so a restarted broker can
	// rebuild the allocation from live pods (labels truncate to 63 chars).
	if meta, ok := pod["metadata"].(map[string]any); ok {
		if annotations, ok := meta["annotations"].(map[string]any); ok {
			annotations[annotationAllocationID] = allocation.ID
			annotations[annotationRunnerID] = strconv.FormatInt(jit.RunnerID, 10)
			if allocation.Request != nil && allocation.Request.WorkflowJobID > 0 {
				annotations[annotationWorkflowJob] = strconv.FormatInt(allocation.Request.WorkflowJobID, 10)
			}
			if mode := strings.TrimSpace(allocation.Metadata[backend.MetadataLaunchModeKey]); mode != "" {
				annotations[annotationLaunchMode] = mode
			}
		}
	}

	namespace := b.namespace(backendCfg)
	status, body, err := b.api.Do(ctx, http.MethodPost, podsPath(namespace, ""), pod)
	if err != nil {
		return backend.ProvisionedRunner{}, err
	}
	switch {
	case status == http.StatusForbidden && strings.Contains(strings.ToLower(kubeMessage(body)), "exceeded quota"):
		// A ResourceQuota rejection means the namespace has no room for the pod.
		return backend.ProvisionedRunner{}, backend.NewAllocationError(
			fmt.Errorf("create runner pod in %s: %s", namespace, kubeMessage(body)),
			backend.ErrBackendCapacityExhausted,
			true,
		)
	case status < 200 || status >= 300:
		// 409 included: a pod left over for this allocation holds a stale
		// registration, so fail rather than adopt it.
		return backend.ProvisionedRunner{}, fmt.Errorf("create runner pod in %s: status %d: %s", namespace, status, kubeMessage(body))
	}
	created = true

	metadata := backend.WithCapabilitiesMetadata(backendCfg, map[string]string{
		"provisioner":    "kubernetes-pod",
		"lifecycle":      "ephemeral",
		"namespace":      namespace,
		"pod_name":       podName(allocation.ID),
		"runner_label":   runnerLabel,
		"target_url":     targetURL,
		"scope_type":     scope.Type,
		metadataRunnerID: strconv.FormatInt(jit.RunnerID, 10),
	})
	return backend.ProvisionedRunner{RunnerLabel: runnerLabel, Metadata: metadata}, nil
}

// Cleanup deletes the allocation's runner pod and its runner registration.
// Either being gone already is not an error. An ephemeral runner that ran its
// job is removed by GitHub; one that never got a job is removed here.
func (b *Backend) Cleanup(ctx context.Context, status model.AllocationStatus) error {
	var errs []error
	if b.api != nil {
		namespace := strings.TrimSpace(status.Metadata["namespace"])
		if namespace == "" {
			if pool, ok := b.pool(status.Pool); ok {
				namespace = b.namespace(pool.Backends[b.name])
			}
		}
		if namespace != "" {
			code, body, err := b.api.Do(ctx, http.MethodDelete, podsPath(namespace, podName(status.ID)), nil)
			switch {
			case err != nil:
				errs = append(errs, err)
			case code != http.StatusNotFound && (code < 200 || code >= 300):
				errs = append(errs, fmt.Errorf("delete runner pod %s/%s: status %d: %s", namespace, podName(status.ID), code, kubeMessage(body)))
			}
		}
	}
	if runnerID, err := strconv.ParseInt(status.Metadata[metadataRunnerID], 10, 64); err == nil && runnerID > 0 && b.registrar != nil {
		scope, err := b.cfg.GitHub.Scope.ForRepository(status.TargetRepository())
		if err == nil {
			err = b.registrar.DeleteRunner(ctx, scope, runnerID)
		}
		var apiErr *github.StatusError
		// 422: the runner is running a job; GitHub removes it when the job ends.
		if err != nil && !(errors.As(err, &apiErr) && apiErr.Code == http.StatusUnprocessableEntity) {
			errs = append(errs, fmt.Errorf("delete runner %d: %w", runnerID, err))
		}
	}
	return errors.Join(errs...)
}

// Capacity counts this backend's live runner pods against the summed
// maxRunners of its enabled pools. Terminating pods, pods on a NotReady
// node, and Pending pods the scheduler rejected as Unschedulable do not
// occupy slots (home#4443, home#4202).
func (b *Backend) Capacity(ctx context.Context) (backend.CapacityStatus, error) {
	return b.capacity(ctx, false)
}

// RestartOccupancy counts anonymous and identified live pods of this backend,
// without borrowing sibling occupancy or treating refusals as occupied slots.
func (b *Backend) RestartOccupancy(ctx context.Context) (int, error) {
	status, err := b.capacity(ctx, true)
	return status.ActiveRunners + status.PendingRunners, err
}

func (b *Backend) capacity(ctx context.Context, exact bool) (result backend.CapacityStatus, resultErr error) {
	maxRunners := 0
	sharedMax := 0
	var guard *model.KubernetesNodeGuardConfig
	pinnedNodes := map[string]struct{}{}
	unpinnedPool := false
	namespaces := map[string]struct{}{}
	for _, pool := range b.cfg.Pools {
		cfg, ok := pool.Backends[b.name]
		if !ok || !cfg.Enabled {
			continue
		}
		maxRunners += cfg.MaxRunners
		if cfg.CrossPoolMaxRunners > 0 && (sharedMax == 0 || cfg.CrossPoolMaxRunners < sharedMax) {
			sharedMax = cfg.CrossPoolMaxRunners
		}
		if cfg.Kubernetes != nil && cfg.Kubernetes.NodeGuard != nil {
			guard = cfg.Kubernetes.NodeGuard
		}
		if cfg.Kubernetes != nil {
			if nodes := pinnedNodeNames(cfg.Kubernetes.PodSpec); len(nodes) > 0 {
				for _, node := range nodes {
					pinnedNodes[node] = struct{}{}
				}
			} else {
				unpinnedPool = true
			}
		} else {
			unpinnedPool = true
		}
		namespaces[b.namespace(cfg)] = struct{}{}
	}
	if sharedMax > 0 && sharedMax < maxRunners {
		maxRunners = sharedMax
	}
	group := model.ResolveCapacityGroup(b.cfg, b.name)
	if group.Cap > 0 && group.Cap < maxRunners {
		maxRunners = group.Cap
	}
	countGroup := !exact && group.Key != "" && group.Cap > 0 && len(group.Members) > 1
	if countGroup {
		for _, pool := range b.cfg.Pools {
			for _, member := range group.Members {
				cfg, ok := pool.Backends[member]
				if !ok || !cfg.Enabled {
					continue
				}
				namespaces[b.namespace(cfg)] = struct{}{}
			}
		}
	}
	defer func() {
		if !exact && guard != nil && resultErr != nil {
			result = backend.CapacityStatus{MaxRunners: maxRunners, ActiveRunners: maxRunners}
			resultErr = nil
		}
	}()
	if maxRunners <= 0 {
		return backend.CapacityStatus{}, fmt.Errorf("backend %s has no configured maxRunners", b.name)
	}
	if b.api == nil {
		return backend.CapacityStatus{}, fmt.Errorf("backend %s needs the broker to run in Kubernetes", b.name)
	}

	status := backend.CapacityStatus{MaxRunners: maxRunners}
	if !exact && b.storageUnavailable(time.Now()) {
		status.ActiveRunners = maxRunners
		status.NodeUnavailable = "runner PVC provisioning unavailable"
		return status, nil
	}
	if !exact && guard != nil {
		if err := b.checkNodeGuard(ctx, guard); err != nil {
			// Capacity collection may pass through errors. A known zero-free snapshot
			// keeps this guarded target closed even under that policy.
			status.ActiveRunners = maxRunners
			status.NodeUnavailable = err.Error()
			return status, nil
		}
	} else if !exact && !unpinnedPool && len(pinnedNodes) > 0 {
		// Pods pinned to specific nodes (nodeName, hostname nodeSelector, or
		// required nodeAffinity hostname terms) can only run there, so those
		// nodes being cordoned or NotReady gates this backend like an
		// explicit guard instead of launching pods that sit Pending.
		nodes := make([]string, 0, len(pinnedNodes))
		for node := range pinnedNodes {
			nodes = append(nodes, node)
		}
		sort.Strings(nodes)
		if err := b.checkPinnedNodes(ctx, nodes); err != nil {
			status.ActiveRunners = maxRunners
			status.NodeUnavailable = err.Error()
			return status, nil
		}
	}
	selector := url.QueryEscape(fmt.Sprintf("%s=%s,%s=%s", labelManagedBy, labelManagedByVal, labelBackend, b.name))
	siblingUsage := 0
	memberSet := map[string]struct{}{string(b.name): {}}
	if countGroup {
		selector = url.QueryEscape(fmt.Sprintf("%s=%s", labelManagedBy, labelManagedByVal))
		memberSet = make(map[string]struct{}, len(group.Members))
		for _, member := range group.Members {
			memberSet[string(member)] = struct{}{}
		}
	}
	nodes := b.newNodeReadiness()
	for namespace := range namespaces {
		code, body, err := b.api.Do(ctx, http.MethodGet, podsPath(namespace, "")+"?labelSelector="+selector, nil)
		if err != nil {
			return backend.CapacityStatus{}, err
		}
		if code < 200 || code >= 300 {
			return backend.CapacityStatus{}, fmt.Errorf("list runner pods in %s: status %d: %s", namespace, code, kubeMessage(body))
		}
		var list podList
		if err := json.Unmarshal(body, &list); err != nil {
			return backend.CapacityStatus{}, fmt.Errorf("decode runner pods in %s: %w", namespace, err)
		}
		if (exact || guard != nil) && list.Items == nil {
			return backend.CapacityStatus{}, fmt.Errorf("runner inventory did not contain items")
		}
		for _, item := range list.Items {
			if exact || countGroup {
				if _, ok := memberSet[item.Metadata.Labels[labelBackend]]; !ok {
					continue
				}
			}
			// Terminating pods, pods on a NotReady node, and unschedulable
			// Pending pods no longer run a job; counting them would hold slots
			// the cluster cannot use (home#4443, home#4202).
			if item.Metadata.DeletionTimestamp != "" || !nodes.ready(ctx, item.Spec.NodeName) || podUnschedulable(item.Status.Phase, item.Status.Conditions) {
				continue
			}
			switch item.Status.Phase {
			case "Running":
				status.ActiveRunners++
			case "Succeeded", "Failed":
				// Terminal pods no longer occupy runner capacity.
				continue
			default:
				status.PendingRunners++
			}
			if countGroup && item.Metadata.Labels[labelBackend] != string(b.name) {
				siblingUsage++
			}
		}
	}
	if countGroup {
		// The observed occupied slots include siblings. Translate the per-backend
		// cap into that same coordinate space before imposing the group cap:
		// free = min(ownCap - ownUsed, groupCap - groupUsed).
		status.MaxRunners = min(group.Cap, maxRunners+siblingUsage)
	}
	return status, nil
}

func (b *Backend) pool(name model.PoolName) (model.PoolConfig, bool) {
	for _, pool := range b.cfg.Pools {
		if pool.Name != name {
			continue
		}
		if _, ok := pool.Backends[b.name]; ok {
			return pool, true
		}
	}
	return model.PoolConfig{}, false
}

func (b *Backend) namespace(cfg model.BackendConfig) string {
	if cfg.Kubernetes != nil {
		if ns := strings.TrimSpace(cfg.Kubernetes.Namespace); ns != "" {
			return ns
		}
	}
	if b.api != nil {
		return b.api.Namespace()
	}
	return ""
}

func (b *Backend) buildPod(pool model.PoolConfig, cfg model.BackendConfig, allocation model.AllocationStatus, jitConfig string, timeout time.Duration, selection model.SizeClassSelection) (map[string]any, error) {
	kcfg := model.KubernetesBackendConfig{}
	if cfg.Kubernetes != nil {
		kcfg = *cfg.Kubernetes
	}

	spec, err := deepCopy(kcfg.PodSpec)
	if err != nil {
		return nil, fmt.Errorf("copy podSpec: %w", err)
	}
	if spec == nil {
		spec = map[string]any{}
	}
	if kcfg.NodeGuard != nil {
		if err := enforceNodeGuard(spec, kcfg.NodeGuard); err != nil {
			return nil, err
		}
	}
	spec["restartPolicy"] = "Never"
	grace := kcfg.DeadlineGrace
	if grace <= 0 {
		grace = defaultDeadlineGrace
	}
	spec["activeDeadlineSeconds"] = int64((timeout + grace) / time.Second)

	containerName := strings.TrimSpace(kcfg.RunnerContainer)
	if containerName == "" {
		containerName = defaultRunnerContainer
	}
	containers, _ := spec["containers"].([]any)
	runnerIndex := -1
	for i, raw := range containers {
		container, ok := raw.(map[string]any)
		if ok && container["name"] == containerName {
			runnerIndex = i
			break
		}
	}
	if runnerIndex < 0 {
		containers = append(containers, map[string]any{"name": containerName})
		runnerIndex = len(containers) - 1
	}
	runner := containers[runnerIndex].(map[string]any)
	if image, _ := runner["image"].(string); strings.TrimSpace(image) == "" {
		image = strings.TrimSpace(kcfg.Image)
		if image == "" {
			image = defaultRunnerImage
		}
		runner["image"] = image
	}
	if _, ok := runner["command"]; !ok {
		runner["command"] = []any{defaultRunnerCommand}
	}

	env, _ := runner["env"].([]any)
	filtered := make([]any, 0, len(env)+1)
	for _, raw := range env {
		if entry, ok := raw.(map[string]any); ok && entry["name"] == envJITConfig {
			continue
		}
		filtered = append(filtered, raw)
	}
	runner["env"] = append(filtered, map[string]any{"name": envJITConfig, "value": jitConfig})
	containers[runnerIndex] = runner
	spec["containers"] = containers
	if selection.OverlaysResources() {
		applySizeClassResources(spec, containerName, selection.Class)
	}

	labels := map[string]any{}
	for key, value := range kcfg.PodLabels {
		labels[key] = value
	}
	labels[labelManagedBy] = labelManagedByVal
	labels[labelBackend] = string(b.name)
	labels[labelAllocation] = labelValue(allocation.ID)
	labels[labelPool] = labelValue(string(pool.Name))
	annotations := map[string]any{}
	for key, value := range kcfg.PodAnnotations {
		annotations[key] = value
	}
	if selection.AnnotatesPod() {
		labels[labelSizeClass] = selection.Name
		annotations[annotationSizeClass] = selection.Name
	}
	if repo := allocation.TargetRepository(); repo != "" {
		annotations[annotationRepository] = repo
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":        podName(allocation.ID),
			"labels":      labels,
			"annotations": annotations,
		},
		"spec": spec,
	}, nil
}

type podList struct {
	Items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			UID               string            `json:"uid"`
			ResourceVersion   string            `json:"resourceVersion"`
			Namespace         string            `json:"namespace"`
			DeletionTimestamp string            `json:"deletionTimestamp"`
			CreationTimestamp time.Time         `json:"creationTimestamp"`
			Labels            map[string]string `json:"labels"`
			Annotations       map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			NodeName string `json:"nodeName"`
		} `json:"spec"`
		Status runnerPodStatus `json:"status"`
	} `json:"items"`
}

func runnerLabels(base, requested []string, runnerLabel string) []string {
	seen := map[string]struct{}{}
	labels := make([]string, 0, len(base)+len(requested)+1)
	for _, value := range append(append(append([]string(nil), base...), requested...), runnerLabel) {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[strings.ToLower(value)]; ok {
			continue
		}
		seen[strings.ToLower(value)] = struct{}{}
		labels = append(labels, value)
	}
	return labels
}

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// podName derives a DNS-1123 pod name from an allocation id.
func podName(allocationID string) string {
	name := invalidNameChars.ReplaceAllString(strings.ToLower(allocationID), "-")
	name = strings.Trim(name, "-")
	if len(name) > 50 {
		name = name[:50]
	}
	return "uecb-runner-" + name
}

var invalidLabelChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func labelValue(value string) string {
	value = invalidLabelChars.ReplaceAllString(value, "-")
	if len(value) > 63 {
		value = value[:63]
	}
	return strings.Trim(value, "-._")
}

type podCondition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
}

// podUnschedulable reports a Pending pod the scheduler has rejected. Those
// pods cannot run a job, so they must not consume backend caps.
func podUnschedulable(phase string, conditions []podCondition) bool {
	if phase != "Pending" {
		return false
	}
	for _, condition := range conditions {
		if condition.Type == "PodScheduled" && condition.Status == "False" && condition.Reason == "Unschedulable" {
			return true
		}
	}
	return false
}

func podsPath(namespace, name string) string {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods", url.PathEscape(namespace))
	if name != "" {
		path += "/" + url.PathEscape(name)
	}
	return path
}

func deepCopy(value map[string]any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var copied map[string]any
	if err := json.Unmarshal(encoded, &copied); err != nil {
		return nil, err
	}
	return copied, nil
}

func kubeMessage(body []byte) string {
	var status struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &status) == nil && status.Message != "" {
		return status.Message
	}
	text := strings.TrimSpace(string(body))
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}

// LiveRunners lists this backend's runner pods that still hold a slot
// (not terminal, not being deleted), with the identity recorded at Provision.
// The broker uses it on startup to rebuild allocations a restart lost.
func (b *Backend) LiveRunners(ctx context.Context) ([]backend.LiveRunner, error) {
	if b.api == nil {
		return nil, fmt.Errorf("backend %s needs the broker to run in Kubernetes", b.name)
	}
	namespaces := map[string]struct{}{}
	for _, pool := range b.cfg.Pools {
		if cfg, ok := pool.Backends[b.name]; ok && cfg.Enabled {
			namespaces[b.namespace(cfg)] = struct{}{}
		}
	}
	selector := url.QueryEscape(fmt.Sprintf("%s=%s,%s=%s", labelManagedBy, labelManagedByVal, labelBackend, b.name))
	var result []backend.LiveRunner
	nodes := b.newNodeReadiness()
	for namespace := range namespaces {
		code, body, err := b.api.Do(ctx, http.MethodGet, podsPath(namespace, "")+"?labelSelector="+selector, nil)
		if err != nil {
			return nil, err
		}
		if code < 200 || code >= 300 {
			return nil, fmt.Errorf("list runner pods in %s: status %d: %s", namespace, code, kubeMessage(body))
		}
		var list podList
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("decode runner pods in %s: %w", namespace, err)
		}
		for _, item := range list.Items {
			if item.Status.Phase == "Succeeded" || item.Status.Phase == "Failed" || item.Metadata.DeletionTimestamp != "" || !nodes.ready(ctx, item.Spec.NodeName) || podUnschedulable(item.Status.Phase, item.Status.Conditions) {
				continue
			}
			id := strings.TrimSpace(item.Metadata.Annotations[annotationAllocationID])
			if id == "" {
				id = strings.TrimSpace(item.Metadata.Labels[labelAllocation])
			}
			if id == "" || podName(id) != item.Metadata.Name {
				// Without a verifiable allocation id the pod is left to capacity-gap holds.
				continue
			}
			runner := backend.LiveRunner{
				AllocationID: id,
				Pool:         model.PoolName(item.Metadata.Labels[labelPool]),
				Repository:   item.Metadata.Annotations[annotationRepository],
				CreatedAt:    item.Metadata.CreationTimestamp,
				Metadata: map[string]string{
					"provisioner":  "kubernetes-pod",
					"lifecycle":    "ephemeral",
					"namespace":    namespace,
					"pod_name":     item.Metadata.Name,
					"runner_label": backend.DefaultRunnerLabel(b.name, id),
				},
			}
			if v := item.Metadata.Annotations[annotationRunnerID]; v != "" {
				runner.Metadata[metadataRunnerID] = v
			}
			if mode := strings.TrimSpace(item.Metadata.Annotations[annotationLaunchMode]); mode != "" {
				runner.Metadata[backend.MetadataLaunchModeKey] = mode
			}
			if v, err := strconv.ParseInt(item.Metadata.Annotations[annotationWorkflowJob], 10, 64); err == nil && v > 0 {
				runner.WorkflowJobID = v
			}
			for _, cs := range item.Status.ContainerStatuses {
				if cs.State.Running != nil {
					runner.RunnerRunning = true
					break
				}
			}
			result = append(result, runner)
		}
	}
	return result, nil
}

// FinishedRunners lists this backend's runner pods that have exited (phase
// Succeeded or Failed, not already being deleted) and still carry a verifiable
// allocation id. With dind as a native sidecar a pod reaches these phases as
// soon as the runner process exits.
func (b *Backend) FinishedRunners(ctx context.Context) ([]backend.FinishedRunner, error) {
	if b.api == nil {
		return nil, fmt.Errorf("backend %s needs the broker to run in Kubernetes", b.name)
	}
	namespaces := map[string]struct{}{}
	for _, pool := range b.cfg.Pools {
		if cfg, ok := pool.Backends[b.name]; ok && cfg.Enabled {
			namespaces[b.namespace(cfg)] = struct{}{}
		}
	}
	selector := url.QueryEscape(fmt.Sprintf("%s=%s,%s=%s", labelManagedBy, labelManagedByVal, labelBackend, b.name))
	var result []backend.FinishedRunner
	for namespace := range namespaces {
		code, body, err := b.api.Do(ctx, http.MethodGet, podsPath(namespace, "")+"?labelSelector="+selector, nil)
		if err != nil {
			return nil, err
		}
		if code < 200 || code >= 300 {
			return nil, fmt.Errorf("list runner pods in %s: status %d: %s", namespace, code, kubeMessage(body))
		}
		var list podList
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("decode runner pods in %s: %w", namespace, err)
		}
		for _, item := range list.Items {
			if item.Metadata.DeletionTimestamp != "" || (item.Status.Phase != "Succeeded" && item.Status.Phase != "Failed") {
				continue
			}
			id := strings.TrimSpace(item.Metadata.Annotations[annotationAllocationID])
			if id == "" {
				id = strings.TrimSpace(item.Metadata.Labels[labelAllocation])
			}
			if id == "" || podName(id) != item.Metadata.Name {
				continue
			}
			runner := backend.FinishedRunner{
				AllocationID: id,
				Pool:         model.PoolName(item.Metadata.Labels[labelPool]),
				Repository:   item.Metadata.Annotations[annotationRepository],
				Failed:       item.Status.Phase == "Failed",
				Metadata: map[string]string{
					"namespace": namespace,
					"pod_name":  item.Metadata.Name,
				},
			}
			if v := item.Metadata.Annotations[annotationRunnerID]; v != "" {
				runner.Metadata[metadataRunnerID] = v
			}
			if runner.Failed && b.ownsPod(item.Metadata.Labels, item.Metadata.Name) {
				container := defaultRunnerContainer
				if pool, ok := b.pool(runner.Pool); ok {
					if cfg := pool.Backends[b.name].Kubernetes; cfg != nil && strings.TrimSpace(cfg.RunnerContainer) != "" {
						container = strings.TrimSpace(cfg.RunnerContainer)
					}
				}
				runner.Diagnostics = failedPodDiagnostics(item.Spec.NodeName, item.Status, container, item.Metadata.Annotations[annotationWorkflowJob])
			}
			result = append(result, runner)
		}
	}
	return result, nil
}

// pinnedNodeNames returns the candidate nodes a pod spec is pinned to, or
// nil when the pod may schedule onto nodes outside a fixed hostname set.
// Pins are read from spec.nodeName, a kubernetes.io/hostname nodeSelector,
// and required nodeAffinity hostname terms (matchExpressions on
// kubernetes.io/hostname, matchFields on metadata.name, operator In). Terms
// are alternatives, so the candidates are their union; a term without a
// hostname In constraint leaves the pod free to land elsewhere and the
// affinity imposes no pin. A hostname nodeSelector ANDs with the affinity
// candidates.
func pinnedNodeNames(spec map[string]any) []string {
	if spec == nil {
		return nil
	}
	if name, _ := spec["nodeName"].(string); strings.TrimSpace(name) != "" {
		return []string{strings.TrimSpace(name)}
	}
	var candidates map[string]struct{}
	if selector, ok := spec["nodeSelector"].(map[string]any); ok {
		if name, _ := selector["kubernetes.io/hostname"].(string); strings.TrimSpace(name) != "" {
			candidates = map[string]struct{}{strings.TrimSpace(name): {}}
		}
	}
	if affinity, ok := spec["affinity"].(map[string]any); ok {
		if nodeAffinity, ok := affinity["nodeAffinity"].(map[string]any); ok {
			if required, ok := nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any); ok {
				if terms, ok := required["nodeSelectorTerms"].([]any); ok && len(terms) > 0 {
					union := map[string]struct{}{}
					constrained := true
					for _, raw := range terms {
						hosts, termConstrained := termHostnameCandidates(raw)
						if !termConstrained {
							constrained = false
							break
						}
						for host := range hosts {
							union[host] = struct{}{}
						}
					}
					if constrained {
						if candidates == nil {
							candidates = union
						} else {
							for host := range candidates {
								if _, ok := union[host]; !ok {
									delete(candidates, host)
								}
							}
						}
					}
				}
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	names := make([]string, 0, len(candidates))
	for name := range candidates {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// termHostnameCandidates extracts one nodeSelectorTerm's hostname In
// constraint. constrained is false when the term carries no hostname In
// expression, meaning it does not bound the pod to a fixed host set.
func termHostnameCandidates(raw any) (map[string]struct{}, bool) {
	term, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	var candidates map[string]struct{}
	excluded := map[string]struct{}{}
	for _, field := range []struct{ list, key string }{
		{"matchExpressions", "kubernetes.io/hostname"},
		{"matchFields", "metadata.name"},
	} {
		exprs, _ := term[field.list].([]any)
		for _, rawExpr := range exprs {
			expr, ok := rawExpr.(map[string]any)
			if !ok || expr["key"] != field.key {
				continue
			}
			values := stringValues(expr["values"])
			switch expr["operator"] {
			case "In":
				if candidates == nil {
					candidates = map[string]struct{}{}
					for _, value := range values {
						candidates[value] = struct{}{}
					}
				} else {
					for host := range candidates {
						found := false
						for _, value := range values {
							if value == host {
								found = true
							}
						}
						if !found {
							delete(candidates, host)
						}
					}
				}
			case "NotIn":
				for _, value := range values {
					excluded[value] = struct{}{}
				}
			}
		}
	}
	if candidates == nil {
		return nil, false
	}
	for host := range excluded {
		delete(candidates, host)
	}
	return candidates, true
}

func stringValues(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				out = append(out, strings.TrimSpace(text))
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				out = append(out, strings.TrimSpace(value))
			}
		}
		return out
	}
	return nil
}

// checkPinnedNodes passes when at least one pinned candidate node is
// schedulable and Ready. When none is, the error lets Provision and
// Capacity treat the backend as exhausted so allocation falls back to the
// next backend instead of creating a pod that sits Pending on a cordoned
// node.
func (b *Backend) checkPinnedNodes(ctx context.Context, names []string) error {
	var errs []error
	for _, name := range names {
		if err := b.checkNodeGuard(ctx, &model.KubernetesNodeGuardConfig{NodeName: name}); err == nil {
			return nil
		} else {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return fmt.Errorf("no pinned node is schedulable: %w", errors.Join(errs...))
}
