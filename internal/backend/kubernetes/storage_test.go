package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestRunnerPVCFailurePausesAdmissionsAndReapsPendingPod(t *testing.T) {
	for _, tc := range []struct {
		name, phase, owner, class, annotations, event string
		age                                           time.Duration
		failed                                        bool
	}{
		{name: "refused", phase: "Pending", owner: "pod-uid", class: "scratch", event: "ProvisioningFailed", failed: true},
		{name: "timeout", phase: "Pending", owner: "pod-uid", class: "scratch", annotations: `{"volume.kubernetes.io/selected-node":"desktop"}`, age: 3 * time.Minute, failed: true},
		{name: "provisioning in progress", phase: "Pending", owner: "pod-uid", class: "scratch", event: "Provisioning", annotations: `{"volume.kubernetes.io/selected-node":"desktop"}`, age: 3 * time.Minute},
		{name: "waiting for consumer", phase: "Pending", owner: "pod-uid", class: "scratch", event: "WaitForFirstConsumer", age: 3 * time.Minute},
		{name: "different claim owner", phase: "Pending", owner: "other-uid", class: "scratch", event: "ProvisioningFailed"},
		{name: "different storage class", phase: "Pending", owner: "pod-uid", class: "other", event: "ProvisioningFailed"},
		{name: "already bound", phase: "Bound", owner: "pod-uid", class: "scratch", event: "ProvisioningFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now()
			cfg := newConfig(t)
			for _, pool := range cfg.Pools {
				if kcfg := pool.Backends[model.BackendKubernetes].Kubernetes; kcfg != nil {
					kcfg.EphemeralStorageClass = "scratch"
				}
			}
			const base = "GET /api/v1/namespaces/arc-runners"
			if tc.annotations == "" {
				tc.annotations = "{}"
			}
			api := &fakeAPI{responses: map[string]response{
				base + "/pods": {http.StatusOK, `{"items":[{"metadata":{"name":"uecb-runner-failed","uid":"pod-uid","resourceVersion":"101","labels":{"app.kubernetes.io/managed-by":"unified-ephemeral-runner-broker","uecb.josh-archer.dev/backend":"kubernetes","uecb.josh-archer.dev/allocation-id":"failed"}},"status":{"phase":"Pending"}}]}`},
				base + "/persistentvolumeclaims": {http.StatusOK, fmt.Sprintf(`{"items":[{"metadata":{"uid":"claim-uid","ownerReferences":[{"kind":"Pod","name":"uecb-runner-failed","uid":%q}],"creationTimestamp":%q,"annotations":%s},"spec":{"storageClassName":%q},"status":{"phase":%q}}]}`,
					tc.owner, now.Add(-tc.age).Format(time.RFC3339Nano), tc.annotations, tc.class, tc.phase)},
				base + "/events": {http.StatusOK, fmt.Sprintf(`{"items":[{"reason":%q,"firstTimestamp":%q,"involvedObject":{"kind":"PersistentVolumeClaim","uid":"claim-uid"}}]}`, tc.event, now.Format(time.RFC3339Nano))},
			}}
			registrar := &fakeRegistrar{}
			b := New(cfg, api, registrar)
			pods, err := b.ReapUnschedulablePods(ctx, now, 2*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.failed {
				if len(pods) != 0 || b.storageUnavailable(now) {
					t.Fatalf("unrelated PVC blocked admission: %+v", pods)
				}
				return
			}
			if len(pods) != 1 || !pods[0].StorageFailure || pods[0].AllocationID != "failed" {
				t.Fatalf("unexpected reaped pods: %+v", pods)
			}
			delete := api.calls[len(api.calls)-1]
			if delete.method != http.MethodDelete || delete.body["preconditions"].(map[string]any)["uid"] != "pod-uid" {
				t.Fatalf("expected UID-guarded pod deletion, got %+v", delete)
			}
			capacity, err := b.Capacity(ctx)
			if err != nil || backend.FreeSlots(capacity) != 0 || capacity.NodeUnavailable == "" {
				t.Fatalf("expected unavailable capacity, got %+v, %v", capacity, err)
			}
			_, err = b.Provision(ctx, model.AllocationRequest{}, model.AllocationStatus{Pool: model.PoolFull})
			if !backend.IsCapacityExhausted(err) || len(registrar.registered) != 0 {
				t.Fatalf("expected fallback before JIT registration, got %v", err)
			}
		})
	}
}

func TestRunnerPVCFailureAllowsOneRecoveryProbe(t *testing.T) {
	b := New(newConfig(t), nil, nil)
	now := time.Now()
	b.blockStorage(now)
	probeAt := now.Add(storageRetryDelay)
	if b.admitStorageProbe("runner", now) || !b.admitStorageProbe("probe", probeAt) || b.admitStorageProbe("second", probeAt) {
		t.Fatal("expected one admitted recovery probe after cooldown")
	}
	b.observeStorageProbe("other", true)
	b.observeStorageProbe("probe", false)
	if b.admitStorageProbe("second", probeAt) {
		t.Fatal("only the Running recovery probe should reopen admission")
	}
	b.observeStorageProbe("probe", true)
	if !b.admitStorageProbe("runner", probeAt) || !b.admitStorageProbe("second", probeAt) {
		t.Fatal("successful probe should reopen admission")
	}
}
