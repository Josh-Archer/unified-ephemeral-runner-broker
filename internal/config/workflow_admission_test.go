package config

import (
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestAPIWorkflowAdmissionConfig(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*model.BrokerConfig)
	}{
		{"valid", nil},
		{"webhook labels", func(c *model.BrokerConfig) { c.Pools[0].WebhookLabels = []string{"restricted"} }},
		{"scale set", func(c *model.BrokerConfig) { c.Pools[0].ScaleSet = model.PoolScaleSetConfig{ID: 1} }},
		{"default", func(c *model.BrokerConfig) { c.Broker.DefaultPool = c.Pools[0].Name }},
		{"hosted", func(c *model.BrokerConfig) { c.Pools[0].HostedOverflow = &model.HostedOverflowConfig{Enabled: true} }},
		{"warm", func(c *model.BrokerConfig) {
			c.Pools[0].Backends[model.BackendAzureFunctions] = model.BackendConfig{WarmMax: 1}
		}},
		{"unsigned path", func(c *model.BrokerConfig) {
			c.Pools[0].APIWorkflowAdmission.WorkflowRef = "different/repo/.github/workflows/stage.yml@refs/heads/main"
		}},
		{"wildcard repo", func(c *model.BrokerConfig) { c.Pools[0].APIWorkflowAdmission.Repository = "example/*" }},
		{"short sha", func(c *model.BrokerConfig) { c.Pools[0].APIWorkflowAdmission.SHA = "main" }},
		{"no expiry", func(c *model.BrokerConfig) { c.Pools[0].APIWorkflowAdmission.ExpiresAt = time.Time{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := model.BrokerConfig{Pools: []model.PoolConfig{{Name: "restricted", Backends: map[model.BackendName]model.BackendConfig{},
				APIWorkflowAdmission: &model.APIWorkflowAdmissionConfig{Repository: "example/repo", Actor: "example-owner", WorkflowRef: "example/repo/.github/workflows/stage.yml@refs/heads/main", SHA: strings.Repeat("1", 40), ExpiresAt: time.Unix(2000, 0)}}}}
			if test.edit != nil {
				test.edit(&c)
			}
			err := validateAPIWorkflowAdmission(c)
			if (err != nil) != (test.edit != nil) {
				t.Fatalf("unexpected validation result: %v", err)
			}
		})
	}
}
