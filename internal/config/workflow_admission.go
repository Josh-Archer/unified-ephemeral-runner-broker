package config

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

var (
	admissionRepo     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	admissionActor    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
	admissionWorkflow = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.ya?ml@refs/heads/main$`)
	admissionCommit   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func validateAPIWorkflowAdmission(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		policy := pool.APIWorkflowAdmission
		if policy == nil {
			continue
		}
		if !admissionRepo.MatchString(policy.Repository) || !admissionActor.MatchString(policy.Actor) ||
			!strings.HasPrefix(policy.WorkflowRef, policy.Repository+"/.github/workflows/") ||
			!admissionWorkflow.MatchString(strings.TrimPrefix(policy.WorkflowRef, policy.Repository+"/.github/workflows/")) ||
			!admissionCommit.MatchString(policy.SHA) || policy.ExpiresAt.IsZero() {
			return fmt.Errorf("pools[%s].apiWorkflowAdmission: a literal repo, actor, main workflow, commit and expiry are required", pool.Name)
		}
		if pool.Name == cfg.Broker.DefaultPool || len(pool.WebhookLabels) > 0 || pool.ScaleSet.Name != "" || pool.ScaleSet.ID != 0 ||
			(pool.HostedOverflow != nil && pool.HostedOverflow.Enabled) {
			return fmt.Errorf("pools[%s].apiWorkflowAdmission: cannot expose the pool through default, webhook, scale set or hosted overflow routing", pool.Name)
		}
		for _, b := range pool.Backends {
			if b.WarmMin != 0 || b.WarmMax != 0 || b.WarmSchedule != nil {
				return fmt.Errorf("pools[%s].apiWorkflowAdmission: backends must be cold only", pool.Name)
			}
		}
	}
	return nil
}
