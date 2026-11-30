package main

import (
	"context"
	"errors"
	"testing"

	githubapi "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

var errRegistrarCalled = errors.New("registrar called")

type stubRegistrar struct{}

func (stubRegistrar) GenerateJITConfig(context.Context, model.GitHubScope, string, string, []string) (githubapi.JITConfig, error) {
	return githubapi.JITConfig{}, errRegistrarCalled
}

func (stubRegistrar) DeleteRunner(context.Context, model.GitHubScope, int64) error { return nil }

type stubSecrets struct{}

func (stubSecrets) ReadSecret(context.Context, string) (map[string]string, error) {
	return map[string]string{"dispatch_url": "https://controller.example.invalid/dispatch"}, nil
}

func TestBuildRegistryGivesDispatchBackendsTheRegistrar(t *testing.T) {
	names := []model.BackendName{
		model.BackendCodeBuild, model.BackendLambda, model.BackendCloudRun, model.BackendAzureFunctions,
		model.BackendAzureVM, model.BackendEC2, model.BackendGCE,
	}
	targets := map[model.BackendName]model.BackendConfig{}
	for _, name := range names {
		targets[name] = model.BackendConfig{Enabled: true, Registration: model.RunnerRegistrationJIT, SecretRef: "launcher"}
	}
	cfg := model.BrokerConfig{
		GitHub: model.GitHubConfig{Scope: model.GitHubScope{Type: model.GitHubScopeRepository, Owner: "example", Repository: "repo"}},
		Pools:  []model.PoolConfig{{Name: model.PoolLite, Backends: targets}},
	}
	registry, _ := buildRegistry(cfg, stubSecrets{}, nil, stubRegistrar{})

	for _, name := range names {
		target, ok := registry.Get(name)
		if !ok {
			t.Fatalf("backend %s missing", name)
		}
		_, err := target.Provision(context.Background(), model.AllocationRequest{Pool: model.PoolLite}, model.AllocationStatus{ID: "a", Pool: model.PoolLite})
		if !errors.Is(err, errRegistrarCalled) {
			t.Fatalf("backend %s did not register through the broker: %v", name, err)
		}
	}
}
