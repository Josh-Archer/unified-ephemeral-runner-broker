package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestTierRuleAppearsInCapacityAndMetrics(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "rootfs":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"0.824"]}]}}`)
		case "empty":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		default:
			t.Errorf("unexpected query")
		}
	}))
	defer server.Close()
	cfg := config.Default()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "memory"}
	cfg.Broker.TierRouting.Enabled = true
	cfg.Broker.TierRouting.Prometheus.URL = server.URL
	cfg.Pools[0].Backends = map[model.BackendName]model.BackendConfig{model.BackendARC: {
		Enabled: true, Healthy: true, MaxRunners: 2, Template: "arc-full",
		TierRules: []model.TierRuleConfig{
			{Name: "rootfs", UsageQuery: "rootfs", HardLimitRatio: 0.82, Action: tier.ActionDisable},
			{Name: "missing", UsageQuery: "empty", HardLimitRatio: 0.5, Action: tier.ActionDisable},
		},
	}}
	svc := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
	decisions, err := tier.NewConfigRefresher(cfg, nil).Refresh(context.Background())
	if err != nil || len(decisions) != 1 {
		t.Fatalf("refresh: %v %+v", err, decisions)
	}
	svc.tierMgr.SetDecision(decisions[0])
	want := "rootfs prometheus value=0.824 threshold=0.82"
	if got := svc.noCapacityCaps(cfg.Pools[0].Name); !strings.Contains(got, want) {
		t.Fatalf("caps: %s", got)
	}
	matrix := svc.BuildCapacitySnapshot(cfg.Pools[0], model.AllocationRequest{})
	if got := matrix[string(model.BackendARC)].Reason; !strings.Contains(got, want) {
		t.Fatalf("matrix: %s", got)
	}
	obs := NewPrometheusObserver(nil)
	svc.observer = obs
	svc.observeTierState()
	requireFloat(t, obs.tierRuleValue.WithLabelValues("arc", "rootfs"), 0.824)
	requireFloat(t, obs.tierRuleTripped.WithLabelValues("arc", "rootfs"), 1)
	if n := testutil.CollectAndCount(obs.tierRuleValue); n != 1 {
		t.Fatalf("expected only the measured rule, got %d", n)
	}
	combined := decisions[0]
	combined.Rules[combined.WinningRuleIndex].Combined = true
	svc.tierMgr.SetDecision(combined)
	if detail := svc.tierBlockDetail(cfg.Pools[0].Name, model.BackendARC); !strings.Contains(detail, "combined-policy") || strings.Contains(detail, "threshold=") {
		t.Fatalf("combined policy must not imply that the usage threshold caused the block: %s", detail)
	}
	got, _ := svc.tierMgr.Decision(cfg.Pools[0].Name, model.BackendARC)
	if len(got.Rules) != 2 || got.Rules[1].HasValue || !got.Rules[1].NoData {
		t.Fatalf("missing reading: %+v", got.Rules)
	}
}

func TestTierBlockedWebhookLogsPressureRules(t *testing.T) {
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "rootfs_usage_ratio":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"scalar","result":[1,"0.824"]}}`)
		case "memory_usage_ratio":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"scalar","result":[1,"0.96"]}}`)
		default:
			t.Errorf("unexpected Prometheus query: %s", r.URL.RawQuery)
		}
	}))
	defer prometheus.Close()

	cfg := workflowQueueConfig()
	cfg.Broker.StateStore = model.StateStoreConfig{Type: "memory"}
	cfg.Broker.TierRouting.Enabled = true
	cfg.Broker.TierRouting.Prometheus.URL = prometheus.URL
	cfg.Pools[0].Backends = map[model.BackendName]model.BackendConfig{
		model.BackendARC: {Enabled: true, Healthy: true, MaxRunners: 1, TierRules: []model.TierRuleConfig{
			{Name: "rootfs", UsageQuery: "rootfs_usage_ratio", HardLimitRatio: 0.82, Action: tier.ActionDisable},
		}},
		model.BackendKubernetes: {Enabled: true, Healthy: true, MaxRunners: 1, TierRules: []model.TierRuleConfig{
			{Name: "memory", UsageQuery: "memory_usage_ratio", HardLimitRatio: 0.95, Action: tier.ActionDisable},
		}},
	}
	svc := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}, testBackend{name: model.BackendKubernetes}), nil)
	if err := svc.Store().Save(model.AllocationStatus{
		ID: "occupied", Pool: model.PoolFull, SelectedBackend: model.BackendARC,
		State: model.StateReady, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	decisions, err := tier.NewConfigRefresher(cfg, nil).Refresh(context.Background())
	if err != nil || len(decisions) != 2 {
		t.Fatalf("refresh: %v %+v", err, decisions)
	}
	manager := tier.NewManager()
	for _, decision := range decisions {
		manager.SetDecision(decision)
	}
	svc.SetTierManager(manager)

	server := newTestServer(t, svc)
	server.SetGitHubWebhook(GitHubWebhookOptions{Secret: func(context.Context) (string, error) { return testWebhookSecret, nil }})
	harness := webhookHarness{t: t, service: svc, handler: server.Handler(), server: server}
	logs := captureLogOutput(t)
	response := harness.send("workflow_job", "tier-pressure", `{"action":"queued","workflow_job":{"id":101,"labels":["shared-runner"]},"repository":{"full_name":"example/project"}}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("webhook returned %d: %s", response.Code, response.Body)
	}
	pending, ok := svc.findByWorkflowJobID(101)
	if !ok || pending.State != model.StatePending || pending.Metadata["queue_reason"] != "tier-blocked" {
		t.Fatalf("expected pending tier-blocked workflow: found=%t status=%+v", ok, pending)
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "event=allocation_pending") || !strings.Contains(line, "reason=tier-blocked") {
			continue
		}
		if !strings.Contains(line, `capacity_caps="arc=pressure-auto-off(rootfs prometheus value=0.824 threshold=0.82`) ||
			!strings.Contains(line, `,kubernetes=pressure-auto-off(memory prometheus value=0.96 threshold=0.95`) {
			t.Fatalf("pending event omitted pressure diagnostics: %s", line)
		}
		if strings.Contains(line, "rootfs_usage_ratio") || strings.Contains(line, "memory_usage_ratio") {
			t.Fatalf("pending event logged PromQL: %s", line)
		}
		return
	}
	t.Fatalf("missing tier-blocked allocation_pending event: %s", logs)
}
