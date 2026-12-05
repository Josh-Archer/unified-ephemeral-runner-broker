package externaldispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type boundRegistrar struct {
	fakeRegistrar
	repo string
	job  int64
	err  error
}

func (r *boundRegistrar) WorkflowJobAssignmentID(_ context.Context, repo string, job int64) (string, error) {
	r.repo, r.job = repo, job
	return "04b4df55-e6b5-57e2-9d48-c1a2faa34219", r.err
}
func TestStrictCloudDispatchRequiresRepositoryAssignment(t *testing.T) {
	for _, tc := range []struct {
		name, repo, mode string
		job              int64
		lookupErr        bool
		wantOK           bool
	}{
		{"bound dispatch", "sample/service", model.RunnerRegistrationJIT, 7, false, true},
		{"missing target", "", model.RunnerRegistrationJIT, 7, false, false},
		{"no job identity", "sample/service", model.RunnerRegistrationJIT, 0, false, false},
		{"launcher", "sample/service", model.RunnerRegistrationLauncher, 7, false, false},
		{"lookup unavailable", "sample/service", model.RunnerRegistrationJIT, 7, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := make(chan dispatchRequest, 1)
			url := serve(t, func(w http.ResponseWriter, r *http.Request) {
				var d dispatchRequest
				if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
					t.Error(err)
				}
				sent <- d
				_, _ = w.Write([]byte(`{}`))
			})
			cfg := newRepoScopedConfig()
			cfg.GitHub.Scope = model.GitHubScope{Type: model.GitHubScopeOwner, Owner: "sample", Repository: "default"}
			for i := range cfg.Pools {
				p := &cfg.Pools[i]
				if p.Name != model.PoolLite {
					continue
				}
				p.Labels = []string{"unused-pool-alias"}
				p.WebhookWorkflowTrust = &model.WebhookWorkflowTrust{Rules: []model.WebhookWorkflowRule{{Repository: "sample/service"}}}
				p.Backends[model.BackendCloudRun] = model.BackendConfig{Enabled: true, SecretRef: "provider", Registration: tc.mode}
			}
			reg := &boundRegistrar{}
			if tc.lookupErr {
				reg.err = errors.New("metadata unavailable")
			}
			b := New(model.BackendCloudRun, cfg, staticSecrets{"provider": {secretKeyDispatchURL: url}})
			b.SetRegistrar(reg)
			req := model.AllocationRequest{Pool: model.PoolLite, JobTimeout: time.Minute, WorkflowJobID: tc.job, TargetRepository: tc.repo}
			alloc := model.AllocationStatus{ID: "unit", Pool: model.PoolLite, Request: &req, RequestedLabels: []string{"canary"}}
			_, err := b.Provision(context.Background(), req, alloc)
			if (err == nil) != tc.wantOK {
				t.Fatalf("provision: %v", err)
			}
			if !tc.wantOK {
				if reg.generated != 0 || len(sent) > 0 {
					t.Fatal("generated a runner or dispatched without a bound job")
				}
				return
			}
			d := <-sent
			if reg.repo != tc.repo || reg.job != tc.job || reg.scope.Repository != "service" || d.Action != "dispatch-bound-job" || d.ExpectedJobID == "" || d.JITConfig != "" || d.BoundJITConfig != testJIT {
				t.Fatal("missing bound dispatch contract")
			}
			for _, lbl := range d.RunnerLabels {
				if lbl == "unused-pool-alias" {
					t.Fatal("registered an unrelated alias")
				}
			}
		})
	}
}
