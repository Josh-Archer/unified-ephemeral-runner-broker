package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const desktopName model.BackendName = "kubernetes-desktop"
const admittedNode = `{"kind":"Node","metadata":{"name":"desktop","labels":{"interactive/schedulable":"true"}},"spec":{},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`

func namedConfig(t *testing.T) model.BrokerConfig {
	t.Helper()
	cfg := newConfig(t)
	target := model.BackendConfig{Enabled: true, Healthy: true, Driver: "kubernetes", MaxRunners: 5, CrossPoolMaxRunners: 5, Kubernetes: &model.KubernetesBackendConfig{
		Namespace: "arc-runners", NodeGuard: &model.KubernetesNodeGuardConfig{NodeName: "desktop", RequiredLabels: map[string]string{"interactive/schedulable": "true"}},
	}}
	for i := range cfg.Pools {
		cfg.Pools[i].Backends[desktopName] = target
	}
	return cfg
}

func TestGuardUnavailableFailsClosedBeforeRegistration(t *testing.T) {
	cases := []struct {
		name      string
		node      response
		inventory response
	}{
		{"missing", response{404, `{}`}, response{200, `{"items":[]}`}},
		{"forbidden", response{403, `{}`}, response{200, `{"items":[]}`}},
		{"malformed", response{200, `{"kind":"Node"}`}, response{200, `{"items":[]}`}},
		{"not-ready", response{200, strings.Replace(admittedNode, `"status":"True"`, `"status":"False"`, 1)}, response{200, `{"items":[]}`}},
		{"revoked", response{200, strings.Replace(admittedNode, `"interactive/schedulable":"true"`, `"interactive/schedulable":"false"`, 1)}, response{200, `{"items":[]}`}},
		{"cordoned", response{200, strings.Replace(admittedNode, `"spec":{}`, `"spec":{"unschedulable":true}`, 1)}, response{200, `{"items":[]}`}},
		{"tainted", response{200, strings.Replace(admittedNode, `"spec":{}`, `"spec":{"taints":[{"effect":"NoSchedule"}]}`, 1)}, response{200, `{"items":[]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": tc.node, "GET /api/v1/namespaces/arc-runners/pods": tc.inventory}}
			reg := &fakeRegistrar{}
			b := NewNamed(namedConfig(t), api, reg, desktopName)
			status, err := b.Capacity(context.Background())
			if err != nil || backend.FreeSlots(status) != 0 || status.MaxRunners != 5 {
				t.Fatalf("capacity=%+v error=%v", status, err)
			}
			_, err = b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"})
			if !backend.IsCapacityExhausted(err) {
				t.Fatalf("want capacity fallback, got %v", err)
			}
			if len(reg.registered) != 0 {
				t.Fatal("unavailable node registered a runner")
			}
		})
	}
}

func TestGuardUnknownInventoryFailsClosed(t *testing.T) {
	for _, inventory := range []response{{403, `{}`}, {200, `{}`}, {200, `not json`}} {
		api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, admittedNode}, "GET /api/v1/namespaces/arc-runners/pods": inventory}}
		status, err := NewNamed(namedConfig(t), api, &fakeRegistrar{}, desktopName).Capacity(context.Background())
		if err != nil || backend.FreeSlots(status) != 0 {
			t.Fatalf("inventory=%+v capacity=%+v err=%v", inventory, status, err)
		}
	}
	status, err := NewNamed(namedConfig(t), nil, nil, desktopName).Capacity(context.Background())
	if err != nil || backend.FreeSlots(status) != 0 {
		t.Fatalf("missing API capacity=%+v err=%v", status, err)
	}
}

func TestNamedTargetSharesCapAndKeepsIndependentIdentity(t *testing.T) {
	api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, admittedNode}, "GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[{"status":{"phase":"Running"}},{"status":{"phase":"Pending"},"metadata":{"deletionTimestamp":"now"}}]}`}}}
	reg := &fakeRegistrar{}
	cfg := namedConfig(t)
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	b := NewNamed(cfg, api, reg, desktopName)
	status, err := b.Capacity(context.Background())
	if err != nil || status.MaxRunners != 5 || status.ActiveRunners != 1 || status.PendingRunners != 0 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	selector, _ := url.QueryUnescape(api.calls[1].path)
	if !strings.Contains(selector, labelBackend+"=kubernetes-desktop") {
		t.Fatalf("selector=%s", selector)
	}
	got, err := b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "one", Pool: model.PoolLite, Repository: "example-owner/home"})
	if err != nil {
		t.Fatal(err)
	}
	if got.RunnerLabel != "uecb-kubernetesdesktop-one" {
		t.Fatalf("runner=%+v", got)
	}
	pod := api.calls[len(api.calls)-1].body
	if pod["metadata"].(map[string]any)["labels"].(map[string]any)[labelBackend] != string(desktopName) {
		t.Fatal("target label wrong")
	}
	spec := pod["spec"].(map[string]any)
	if spec["nodeSelector"].(map[string]any)["interactive/schedulable"] != "true" {
		t.Fatal("missing admission selector")
	}
	encoded, _ := json.Marshal(spec)
	if !strings.Contains(string(encoded), `"matchFields":[{"key":"metadata.name","operator":"In","values":["desktop"]}]`) {
		t.Fatalf("missing exact node constraint: %s", encoded)
	}
	if err := b.Cleanup(context.Background(), model.AllocationStatus{ID: "one", Pool: model.PoolLite, Repository: "example-owner/home", Metadata: got.Metadata}); err != nil {
		t.Fatal(err)
	}
	if api.calls[len(api.calls)-1].method != http.MethodDelete || len(reg.deleted) != 1 {
		t.Fatal("named target not cleaned up")
	}
	builtin := New(cfg, api, reg)
	if _, err := builtin.Capacity(context.Background()); err != nil {
		t.Fatal(err)
	}
	selector, _ = url.QueryUnescape(api.calls[len(api.calls)-1].path)
	if !strings.Contains(selector, labelBackend+"=kubernetes") || strings.Contains(selector, "kubernetes-desktop") {
		t.Fatalf("builtin selector=%s", selector)
	}
}

func TestNodeGuardPreservesEveryAffinityAlternative(t *testing.T) {
	spec := map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": []any{map[string]any{}, map[string]any{"matchFields": []any{map[string]any{"key": "metadata.name", "operator": "NotIn", "values": []any{"excluded"}}}}}}}}}
	if err := enforceNodeGuard(spec, &model.KubernetesNodeGuardConfig{NodeName: "desktop", RequiredLabels: map[string]string{"admitted": "true"}}); err != nil {
		t.Fatal(err)
	}
	terms := spec["affinity"].(map[string]any)["nodeAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)["nodeSelectorTerms"].([]any)
	for _, raw := range terms {
		fields := raw.(map[string]any)["matchFields"].([]any)
		last := fields[len(fields)-1].(map[string]any)
		if last["values"].([]any)[0] != "desktop" {
			t.Fatal("node guard not ANDed into every alternative")
		}
	}
}

func TestNamedTargetValidationRejectsUnsafeConfiguration(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*model.BrokerConfig)
	}{
		{"builtin-collision", func(cfg *model.BrokerConfig) {
			cfg.Pools[0].Backends[model.BackendEC2] = cfg.Pools[0].Backends[desktopName]
		}},
		{"missing-cap", func(cfg *model.BrokerConfig) {
			c := cfg.Pools[0].Backends[desktopName]
			c.CrossPoolMaxRunners = 0
			cfg.Pools[0].Backends[desktopName] = c
		}},
		{"different-cap", func(cfg *model.BrokerConfig) {
			c := cfg.Pools[0].Backends[desktopName]
			c.CrossPoolMaxRunners = 6
			cfg.Pools[0].Backends[desktopName] = c
		}},
		{"different-target", func(cfg *model.BrokerConfig) {
			target := cfg.Pools[0].Backends[desktopName]
			copy := *target.Kubernetes
			copy.Namespace = "other-runners"
			target.Kubernetes = &copy
			cfg.Pools[0].Backends[desktopName] = target
		}},
		{"different-driver", func(cfg *model.BrokerConfig) {
			c := cfg.Pools[0].Backends[desktopName]
			c.Driver = ""
			cfg.Pools[0].Backends[desktopName] = c
		}},
		{"node-name-bypass", func(cfg *model.BrokerConfig) {
			cfg.Pools[0].Backends[desktopName].Kubernetes.PodSpec = map[string]any{"nodeName": "desktop"}
		}},
		{"conflicting-label", func(cfg *model.BrokerConfig) {
			cfg.Pools[0].Backends[desktopName].Kubernetes.PodSpec = map[string]any{"nodeSelector": map[string]any{"interactive/schedulable": "false"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := namedConfig(t)
			tc.mutate(&cfg)
			if err := config.Validate(cfg); err == nil {
				t.Fatal("unsafe config accepted")
			}
		})
	}
}

func TestGuardRejectsFullOrUnknownInventoryBeforeRegistration(t *testing.T) {
	for _, inventory := range []response{{403, `{}`}, {200, `{"items":[{},{},{},{},{}]}`}} {
		api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, admittedNode}, "GET /api/v1/namespaces/arc-runners/pods": inventory}}
		registrar := &fakeRegistrar{}
		_, err := NewNamed(namedConfig(t), api, registrar, desktopName).Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"})
		if !backend.IsCapacityExhausted(err) || len(registrar.registered) != 0 {
			t.Fatalf("full/unknown target must fall back before JIT: error=%v registrations=%v", err, registrar.registered)
		}
	}
}

func TestConfiguredPodMetadataCannotReplaceBrokerOwnership(t *testing.T) {
	cfg := newConfig(t)
	for _, pool := range cfg.Pools {
		if target, ok := pool.Backends[model.BackendKubernetes]; ok {
			target.Kubernetes.PodLabels = map[string]string{"interactive-controller/evictable": "true", labelManagedBy: "spoof", labelBackend: "spoof", labelPool: "spoof", labelAllocation: "spoof"}
			target.Kubernetes.PodAnnotations = map[string]string{"interactive-controller/eviction-policy": "lossy", annotationRepository: "spoof"}
		}
	}
	api := &fakeAPI{}
	_, err := New(cfg, api, &fakeRegistrar{}).Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "one", Pool: model.PoolFull, Repository: "example-owner/home"})
	if err != nil {
		t.Fatal(err)
	}
	metadata := api.calls[0].body["metadata"].(map[string]any)
	labels := metadata["labels"].(map[string]any)
	if labels[labelManagedBy] != labelManagedByVal || labels[labelBackend] != string(model.BackendKubernetes) || labels[labelPool] != "full" || labels[labelAllocation] != "one" || labels["interactive-controller/evictable"] != "true" {
		t.Fatalf("ownership labels=%v", labels)
	}
	annotations := metadata["annotations"].(map[string]any)
	if annotations[annotationRepository] != "example-owner/home" || annotations["interactive-controller/eviction-policy"] != "lossy" {
		t.Fatalf("annotations=%v", annotations)
	}
}

func TestLogicalARCNameCanMigrateToKubernetesDriver(t *testing.T) {
	cfg := namedConfig(t)
	for i := range cfg.Pools {
		cfg.Pools[i].Backends[model.BackendARC] = cfg.Pools[i].Backends[desktopName]
		delete(cfg.Pools[i].Backends, desktopName)
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Pools[1].Backends[model.BackendARC] = model.BackendConfig{Enabled: true, Healthy: true, MaxRunners: 5}
	if err := config.Validate(cfg); err == nil {
		t.Fatal("mixed physical drivers accepted under logical arc name")
	}
}

func TestGuardUnavailableReportsNodeUnavailable(t *testing.T) {
	notReady := strings.Replace(admittedNode, `"status":"True"`, `"status":"Unknown"`, 1)
	api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, notReady}, "GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`}}}
	b := NewNamed(namedConfig(t), api, &fakeRegistrar{}, desktopName)
	status, err := b.Capacity(context.Background())
	if err != nil || status.NodeUnavailable == "" || backend.FreeSlots(status) != 0 {
		t.Fatalf("capacity=%+v err=%v, want node-unavailable zero capacity", status, err)
	}
	count, err := b.RestartOccupancy(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("restart occupancy = %d, %v; want actual empty inventory", count, err)
	}
	api.responses["GET /api/v1/namespaces/arc-runners/pods"] = response{503, "{}"}
	if _, err := b.RestartOccupancy(context.Background()); err == nil {
		t.Fatal("restart inventory failure concealed by admission fallback")
	}
}

func pinnedConfig(t *testing.T) model.BrokerConfig {
	t.Helper()
	cfg := newConfig(t)
	target := model.BackendConfig{Enabled: true, Healthy: true, Driver: "kubernetes", MaxRunners: 5, Kubernetes: &model.KubernetesBackendConfig{
		Namespace: "arc-runners",
		PodSpec:   map[string]any{"nodeSelector": map[string]any{"kubernetes.io/hostname": "desktop"}},
	}}
	for i := range cfg.Pools {
		cfg.Pools[i].Backends[desktopName] = target
	}
	return cfg
}

func TestPinnedNodeWithoutGuardGatesCapacityAndProvision(t *testing.T) {
	cases := map[string]string{
		"not-ready": strings.Replace(admittedNode, `"status":"True"`, `"status":"False"`, 1),
		"cordoned":  strings.Replace(admittedNode, `"spec":{}`, `"spec":{"unschedulable":true}`, 1),
		"tainted":   strings.Replace(admittedNode, `"spec":{}`, `"spec":{"taints":[{"effect":"NoSchedule"}]}`, 1),
	}
	for name, node := range cases {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, node}, "GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`}}}
			reg := &fakeRegistrar{}
			b := NewNamed(pinnedConfig(t), api, reg, desktopName)
			status, err := b.Capacity(context.Background())
			if err != nil || backend.FreeSlots(status) != 0 || status.NodeUnavailable == "" {
				t.Fatalf("capacity=%+v err=%v", status, err)
			}
			_, err = b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"})
			if !backend.IsCapacityExhausted(err) || len(reg.registered) != 0 {
				t.Fatalf("want capacity fallback without registration, got %v registered=%d", err, len(reg.registered))
			}
		})
	}
	api := &fakeAPI{responses: map[string]response{"GET /api/v1/nodes/desktop": {200, admittedNode}, "GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[{"status":{"phase":"Running"}}]}`}}}
	status, err := NewNamed(pinnedConfig(t), api, &fakeRegistrar{}, desktopName).Capacity(context.Background())
	if err != nil || status.NodeUnavailable != "" || backend.FreeSlots(status) != status.MaxRunners-1 {
		t.Fatalf("ready pinned node capacity=%+v err=%v", status, err)
	}
}

// affinityPinnedConfig mirrors the home cluster's single-host backends: the
// pin lives in required nodeAffinity hostname terms, not nodeSelector.
func affinityPinnedConfig(t *testing.T, hosts ...string) model.BrokerConfig {
	t.Helper()
	cfg := newConfig(t)
	values := make([]any, 0, len(hosts))
	for _, host := range hosts {
		values = append(values, host)
	}
	target := model.BackendConfig{Enabled: true, Healthy: true, Driver: "kubernetes", MaxRunners: 5, Kubernetes: &model.KubernetesBackendConfig{
		Namespace: "arc-runners",
		PodSpec: map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": []any{
				map[string]any{"matchExpressions": []any{
					map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": values},
					map[string]any{"key": "kubernetes.io/arch", "operator": "In", "values": []any{"amd64"}},
				}},
			}},
			"preferredDuringSchedulingIgnoredDuringExecution": []any{
				map[string]any{"weight": 100, "preference": map[string]any{"matchExpressions": []any{
					map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": values},
				}}},
			},
		}}},
	}}
	for i := range cfg.Pools {
		cfg.Pools[i].Backends[desktopName] = target
	}
	return cfg
}

func nodeBody(name string, unschedulable bool) string {
	spec := `"spec":{}`
	if unschedulable {
		spec = `"spec":{"unschedulable":true}`
	}
	return `{"kind":"Node","metadata":{"name":"` + name + `"},` + spec + `,"status":{"conditions":[{"type":"Ready","status":"True"}]}}`
}

func TestAffinityPinnedCordonedNodeGatesCapacityAndProvision(t *testing.T) {
	// Regression (2026-12-18): the pinned node was cordoned, but the backend pinning
	// runners to it via required nodeAffinity still allocated, and the pod
	// sat Pending instead of the pool falling back to another backend.
	api := &fakeAPI{responses: map[string]response{
		"GET /api/v1/nodes/desktop":               {200, nodeBody("desktop", true)},
		"GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`},
	}}
	reg := &fakeRegistrar{}
	b := NewNamed(affinityPinnedConfig(t, "desktop"), api, reg, desktopName)
	status, err := b.Capacity(context.Background())
	if err != nil || backend.FreeSlots(status) != 0 || status.NodeUnavailable == "" {
		t.Fatalf("capacity=%+v err=%v", status, err)
	}
	_, err = b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"})
	if !backend.IsCapacityExhausted(err) || len(reg.registered) != 0 {
		t.Fatalf("want capacity fallback without registration, got %v registered=%d", err, len(reg.registered))
	}
	for _, call := range api.calls {
		if call.method == http.MethodPost {
			t.Fatal("runner pod created for a cordoned pinned node")
		}
	}
}

func TestAffinityPinnedSchedulableNodeLaunches(t *testing.T) {
	api := &fakeAPI{responses: map[string]response{
		"GET /api/v1/nodes/desktop":               {200, nodeBody("desktop", false)},
		"GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`},
	}}
	reg := &fakeRegistrar{}
	b := NewNamed(affinityPinnedConfig(t, "desktop"), api, reg, desktopName)
	status, err := b.Capacity(context.Background())
	if err != nil || status.NodeUnavailable != "" || backend.FreeSlots(status) != status.MaxRunners {
		t.Fatalf("capacity=%+v err=%v", status, err)
	}
	if _, err := b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"}); err != nil {
		t.Fatalf("provision on schedulable pinned node: %v", err)
	}
	if len(reg.registered) != 1 {
		t.Fatalf("registered=%d, want 1", len(reg.registered))
	}
}

func TestAffinityPinnedOneOfSeveralHostsCordonedLaunches(t *testing.T) {
	api := &fakeAPI{responses: map[string]response{
		"GET /api/v1/nodes/desktop":               {200, nodeBody("desktop", true)},
		"GET /api/v1/nodes/other":                 {200, nodeBody("other", false)},
		"GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`},
	}}
	reg := &fakeRegistrar{}
	b := NewNamed(affinityPinnedConfig(t, "desktop", "other"), api, reg, desktopName)
	status, err := b.Capacity(context.Background())
	if err != nil || status.NodeUnavailable != "" || backend.FreeSlots(status) != status.MaxRunners {
		t.Fatalf("capacity=%+v err=%v", status, err)
	}
	if _, err := b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"}); err != nil {
		t.Fatalf("provision with one schedulable pinned host: %v", err)
	}
}

func TestUnpinnedBackendSkipsNodeCheck(t *testing.T) {
	cfg := newConfig(t)
	target := model.BackendConfig{Enabled: true, Healthy: true, Driver: "kubernetes", MaxRunners: 5, Kubernetes: &model.KubernetesBackendConfig{
		Namespace: "arc-runners",
		PodSpec: map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": []any{
				map[string]any{"matchExpressions": []any{
					map[string]any{"key": "kubernetes.io/arch", "operator": "In", "values": []any{"amd64"}},
				}},
			}},
		}}},
	}}
	for i := range cfg.Pools {
		cfg.Pools[i].Backends[desktopName] = target
	}
	api := &fakeAPI{responses: map[string]response{
		"GET /api/v1/namespaces/arc-runners/pods": {200, `{"items":[]}`},
	}}
	b := NewNamed(cfg, api, &fakeRegistrar{}, desktopName)
	if _, err := b.Provision(context.Background(), model.AllocationRequest{}, model.AllocationStatus{ID: "a", Pool: model.PoolLite, Repository: "example-owner/home"}); err != nil {
		t.Fatalf("unpinned provision: %v", err)
	}
	for _, call := range api.calls {
		if strings.HasPrefix(call.path, "/api/v1/nodes/") {
			t.Fatalf("unpinned backend read node state: %s %s", call.method, call.path)
		}
	}
}

func TestPinnedNodeNames(t *testing.T) {
	affinity := func(terms ...any) map[string]any {
		return map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": terms},
		}}}
	}
	hostnameIn := func(values ...any) map[string]any {
		return map[string]any{"matchExpressions": []any{
			map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": values},
		}}
	}
	cases := []struct {
		name string
		spec map[string]any
		want []string
	}{
		{"nil", nil, nil},
		{"nodeName", map[string]any{"nodeName": "a"}, []string{"a"}},
		{"nodeSelector", map[string]any{"nodeSelector": map[string]any{"kubernetes.io/hostname": "a"}}, []string{"a"}},
		{"affinity single", affinity(hostnameIn("a")), []string{"a"}},
		{"affinity multi value", affinity(hostnameIn("b", "a")), []string{"a", "b"}},
		{"affinity multi term union", affinity(hostnameIn("a"), hostnameIn("b")), []string{"a", "b"}},
		{"affinity term without hostname", affinity(hostnameIn("a"), map[string]any{"matchExpressions": []any{
			map[string]any{"key": "kubernetes.io/arch", "operator": "In", "values": []any{"amd64"}},
		}}), nil},
		{"affinity NotIn only", affinity(map[string]any{"matchExpressions": []any{
			map[string]any{"key": "kubernetes.io/hostname", "operator": "NotIn", "values": []any{"a"}},
		}}), nil},
		{"affinity In minus NotIn", affinity(map[string]any{"matchExpressions": []any{
			map[string]any{"key": "kubernetes.io/hostname", "operator": "In", "values": []any{"a", "b"}},
			map[string]any{"key": "kubernetes.io/hostname", "operator": "NotIn", "values": []any{"a"}},
		}}), []string{"b"}},
		{"matchFields metadata.name", affinity(map[string]any{"matchFields": []any{
			map[string]any{"key": "metadata.name", "operator": "In", "values": []any{"a"}},
		}}), []string{"a"}},
		{"selector intersects affinity", func() map[string]any {
			spec := affinity(hostnameIn("a", "b"))
			spec["nodeSelector"] = map[string]any{"kubernetes.io/hostname": "b"}
			return spec
		}(), []string{"b"}},
		{"preferred only", map[string]any{"affinity": map[string]any{"nodeAffinity": map[string]any{
			"preferredDuringSchedulingIgnoredDuringExecution": []any{
				map[string]any{"weight": 100, "preference": hostnameIn("a")},
			},
		}}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pinnedNodeNames(tc.spec)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("pinnedNodeNames=%v, want %v", got, tc.want)
			}
		})
	}
}
