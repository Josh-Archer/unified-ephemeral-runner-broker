package config

import (
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestValidateWebhookWorkflowTrust(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*model.PoolConfig)
		wantErr bool
	}{
		{"valid", nil, false},
		{"default off", func(p *model.PoolConfig) { p.WebhookWorkflowTrust = nil }, false},
		{"empty opts fail closed", func(p *model.PoolConfig) { p.WebhookWorkflowTrust.Rules = nil }, true},
		{"wildcard repository", func(p *model.PoolConfig) { p.WebhookRepositories = []string{"owner/*"} }, true},
		{"unlisted repository", func(p *model.PoolConfig) { p.WebhookWorkflowTrust.Rules[0].Repository = "owner/other" }, true},
		{"glob path", func(p *model.PoolConfig) { p.WebhookWorkflowTrust.Rules[0].Path = ".github/workflows/*.yml" }, true},
		{"pull request event", func(p *model.PoolConfig) { p.WebhookWorkflowTrust.Rules[0].Event = "pull_request" }, true},
		{"scale set alternate demand", func(p *model.PoolConfig) { p.ScaleSet.Name = "other-demand" }, true},
		{"hosted alternate demand", func(p *model.PoolConfig) { p.HostedOverflow = &model.HostedOverflowConfig{} }, true},
		{"warm alternate demand", func(p *model.PoolConfig) { p.Backends[model.BackendARC] = model.BackendConfig{WarmMax: 1} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := model.PoolConfig{WebhookLabels: []string{"canary"}, WebhookRepositories: []string{"owner/repo"},
				WebhookWorkflowTrust: &model.WebhookWorkflowTrust{Rules: []model.WebhookWorkflowRule{{
					Repository: "owner/repo", Path: ".github/workflows/canary.yml", Job: "Canary job", Event: "workflow_dispatch",
				}}}, Backends: map[model.BackendName]model.BackendConfig{model.BackendARC: {}}}
			if tc.edit != nil {
				tc.edit(&p)
			}
			if err := validateWebhookWorkflowTrust(p); (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wanted error = %t", err, tc.wantErr)
			}
		})
	}
}
