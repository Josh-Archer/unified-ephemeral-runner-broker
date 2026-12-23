package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// GitHub Actions variable names: letters, digits and underscores, not
// starting with a digit or GITHUB_.
var actionsVariableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var ownerRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

func validateHostedOverflow(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		overflow := pool.HostedOverflow
		if overflow == nil || !overflow.Enabled {
			continue
		}
		prefix := fmt.Sprintf("pools[%s].hostedOverflow", pool.Name)
		if len(pool.WebhookLabels) == 0 {
			return fmt.Errorf("%s needs webhookLabels: only webhook-queued jobs can be steered by a repository variable", prefix)
		}
		name := strings.TrimSpace(overflow.Variable)
		if !actionsVariableName.MatchString(name) || strings.HasPrefix(strings.ToUpper(name), "GITHUB_") {
			return fmt.Errorf("%s.variable %q is not a valid GitHub Actions variable name", prefix, overflow.Variable)
		}
		self := strings.TrimSpace(overflow.SelfHostedValue)
		hosted := strings.TrimSpace(overflow.HostedValue)
		if self == "" || hosted == "" {
			return fmt.Errorf("%s.selfHostedValue and hostedValue are required", prefix)
		}
		if self == hosted {
			return fmt.Errorf("%s.selfHostedValue and hostedValue must differ", prefix)
		}
		if len(overflow.Repositories) == 0 {
			return fmt.Errorf("%s.repositories must list at least one owner/repo", prefix)
		}
		seen := map[string]bool{}
		for _, repo := range overflow.Repositories {
			repo = strings.TrimSpace(repo)
			if !ownerRepo.MatchString(repo) {
				return fmt.Errorf("%s.repositories entry %q must be owner/repo", prefix, repo)
			}
			if seen[strings.ToLower(repo)] {
				return fmt.Errorf("%s.repositories lists %q twice", prefix, repo)
			}
			seen[strings.ToLower(repo)] = true
		}
		onlySeen := map[string]bool{}
		for _, repo := range overflow.SelfHostedOnlyRepositories {
			key := strings.ToLower(strings.TrimSpace(repo))
			if !seen[key] {
				return fmt.Errorf("%s.selfHostedOnlyRepositories entry %q must be in repositories", prefix, repo)
			}
			if onlySeen[key] {
				return fmt.Errorf("%s.selfHostedOnlyRepositories lists %q twice", prefix, repo)
			}
			onlySeen[key] = true
		}
		if overflow.SaturateAfter < 0 || (overflow.SaturateAfter > 0 && overflow.SaturateAfter < 30*time.Second) {
			return fmt.Errorf("%s.saturateAfter must be at least 30s", prefix)
		}
		if overflow.RecoverAfter < 0 {
			return fmt.Errorf("%s.recoverAfter must not be negative", prefix)
		}
		if len(overflow.BudgetRules) > 0 && !cfg.Broker.TierRouting.Enabled {
			return fmt.Errorf("%s.budgetRules need broker.tierRouting.enabled", prefix)
		}
		if overflow.HardLimitRatio < 0 || overflow.HardLimitRatio > 1 {
			return fmt.Errorf("%s.hardLimitRatio must be between 0 and 1", prefix)
		}
		if overflow.IncludedUSD < 0 {
			return fmt.Errorf("%s.includedUSD must not be negative", prefix)
		}
		if overflow.IncludedMinutes < 0 {
			return fmt.Errorf("%s.includedMinutes must not be negative", prefix)
		}
		if overflow.HostedRatio < 0 || overflow.HostedRatio > 1 {
			return fmt.Errorf("%s.hostedRatio must be between 0 and 1", prefix)
		}
		if overflow.HostedPeriod < 0 || (overflow.HostedPeriod > 0 && overflow.HostedPeriod < time.Minute) {
			return fmt.Errorf("%s.hostedPeriod must be at least 1m", prefix)
		}
	}
	return nil
}
