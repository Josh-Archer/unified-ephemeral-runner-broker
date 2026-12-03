package config

import (
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestValidateRollingDayStartGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		edit func(*model.BrokerConfig)
	}{
		{name: "two cloud providers and unrelated local"},
		{name: "no persistence", want: "type=file", edit: func(c *model.BrokerConfig) { c.Broker.StateStore.Type = "memory" }},
		{name: "postgres unsupported", want: "type=file", edit: func(c *model.BrokerConfig) { c.Broker.StateStore.Type = "postgres" }},
		{name: "zero limit", want: "positive rollingDayStarts", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.RateLimit.RollingDayStarts = 0 })
		}},
		{name: "different limits", want: "same rollingDayStarts", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.RateLimit.RollingDayStarts = 6 })
		}},
		{name: "two group names", want: "one group", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.RateLimit.RollingDayStartGroup = "typo" })
		}},
		{name: "malformed group", want: "DNS label", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.RateLimit.RollingDayStartGroup = "Bad Group" })
		}},
		{name: "implicit remote", want: "must join", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.RateLimit = model.RateLimitConfig{} })
		}},
		{name: "disabled ungrouped remote", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.Enabled = false; b.RateLimit = model.RateLimitConfig{} })
		}},
		{name: "warm cloud", want: "cold-only", edit: func(c *model.BrokerConfig) { editGroupedCloud(c, func(b *model.BackendConfig) { b.WarmMax = 1 }) }},
		{name: "remote driver alias", want: "cold-only", edit: func(c *model.BrokerConfig) {
			editGroupedCloud(c, func(b *model.BackendConfig) { b.Driver = "kubernetes" })
		}},
		{name: "hosted escape", want: "hostedOverflow", edit: func(c *model.BrokerConfig) { c.Pools[0].HostedOverflow = &model.HostedOverflowConfig{Enabled: true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := model.BrokerConfig{}
			c.Broker.StateStore.Type = "file"
			cloud := model.BackendConfig{Enabled: true, RateLimit: model.RateLimitConfig{RollingDayStarts: 5, RollingDayStartGroup: "large-overflow"}}
			c.Pools = []model.PoolConfig{{Name: "large", Backends: map[model.BackendName]model.BackendConfig{
				model.BackendCloudRun: cloud, model.BackendCodeBuild: cloud, model.BackendKubernetes: {Enabled: true},
			}}}
			if tc.edit != nil {
				tc.edit(&c)
			}
			err := validateRollingDayStartGroups(c)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func editGroupedCloud(c *model.BrokerConfig, edit func(*model.BackendConfig)) {
	m := c.Pools[0].Backends
	b := m[model.BackendCloudRun]
	edit(&b)
	m[model.BackendCloudRun] = b
}
