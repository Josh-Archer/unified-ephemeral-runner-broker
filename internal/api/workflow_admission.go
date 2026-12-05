package api

import (
	"context"
	"errors"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

var errAPIWorkflowAdmissionDenied = errors.New("pool requires its configured GitHub Actions workflow identity")

func authorizeAPIWorkflowAdmission(ctx context.Context, pool model.PoolConfig, now time.Time) error {
	policy := pool.APIWorkflowAdmission
	if policy == nil {
		return nil
	}
	claims, ok := principalFromContext(ctx)
	if !ok || !now.Before(policy.ExpiresAt) || claims.Repository != policy.Repository ||
		claims.Actor != policy.Actor || claims.WorkflowRef != policy.WorkflowRef || claims.SHA != policy.SHA ||
		claims.Ref != "refs/heads/main" || claims.EventName != "workflow_dispatch" || claims.RunAttempt != "1" {
		return errAPIWorkflowAdmissionDenied
	}
	return nil
}
