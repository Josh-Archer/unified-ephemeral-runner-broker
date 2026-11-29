package api

import (
	"context"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestLocalTransactionalCapacityFallback(t *testing.T) {
	const ai model.BackendName = "kubernetes-preferred"
	const desktop model.BackendName = "kubernetes-peer"
	const home model.PoolName = "home-queue"
	for _, tt := range []struct {
		name           string
		pinned         bool
		desktopEnabled bool
		expected       model.AllocationState
	}{
		{"automatic falls back", false, true, model.StateReady},
		{"explicit pin does not fall back", true, true, model.StatePending},
		{"does not spill to enabled cloud", false, false, model.StatePending},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			a := model.BackendConfig{Driver: "kubernetes", Enabled: true, Healthy: true, Weight: 10, MaxRunners: 4, CrossPoolMaxRunners: 2, WarmMin: 1, WarmMax: 1}
			d := model.BackendConfig{Driver: "kubernetes", Enabled: tt.desktopEnabled, Healthy: true, Weight: 1, MaxRunners: 4}
			cloud := model.BackendConfig{Enabled: true, Healthy: true, Weight: 1, MaxRunners: 4}
			pool := model.PoolConfig{Name: home, Backends: map[model.BackendName]model.BackendConfig{
				model.BackendARC: {Enabled: false}, ai: a, desktop: d, model.BackendLambda: cloud,
			}}
			svc := NewService(model.BrokerConfig{
				Broker: model.BrokerRuntimeConfig{DefaultPool: home, DefaultJobTimeout: time.Minute, Queue: model.AdmissionQueueConfig{Enabled: true}},
				Pools:  []model.PoolConfig{pool, {Name: "other", Backends: map[model.BackendName]model.BackendConfig{ai: a}}},
			}, backend.NewRegistry(testBackend{name: ai}, testBackend{name: desktop}, testBackend{name: model.BackendLambda}), nil)
			svc.now = func() time.Time { return now }
			for _, active := range []model.AllocationStatus{
				{ID: "ai-warm", Pool: home, SelectedBackend: ai, State: model.StateWarm, ExpiresAt: now.Add(time.Minute), CreatedAt: now},
				{ID: "ai-other", Pool: "other", SelectedBackend: ai, State: model.StateReady, ExpiresAt: now.Add(time.Minute), CreatedAt: now},
			} {
				if err := svc.store.Save(active); err != nil {
					t.Fatal(err)
				}
			}
			req := model.AllocationRequest{Pool: home, WorkflowJobID: 12345, JobTimeout: time.Minute}
			if tt.pinned {
				name := ai
				req.Backend = &name
			}
			st, err := svc.Allocate(context.Background(), req)
			if err != nil || st.State != tt.expected {
				t.Fatalf("state=%s backend=%s err=%v, want %s", st.State, st.SelectedBackend, err, tt.expected)
			}
			if st.State == model.StateReady && st.SelectedBackend != desktop {
				t.Fatalf("wrong fallback backend: %s", st.SelectedBackend)
			}
			if !tt.pinned && (st.Request == nil || st.Request.Backend != nil) {
				t.Fatal("automatic choice became a durable caller pin")
			}
			if svc.store.CountBackendActive(ai) != 2 {
				t.Fatal("preferred backend capacity modified")
			}
			if svc.store.CountBackendActive(model.BackendLambda) != 0 {
				t.Fatal("cloud capacity was used")
			}
		})
	}
}
