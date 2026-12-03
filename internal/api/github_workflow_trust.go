package api

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type trustedWorkflowJobKey struct{}

type trustedWorkflowJob struct {
	pool       model.PoolName
	jobID      int64
	repository string
}

func withTrustedWorkflowJob(ctx context.Context, pool model.PoolName, jobID int64, repository string) context.Context {
	return context.WithValue(ctx, trustedWorkflowJobKey{}, trustedWorkflowJob{pool, jobID, repository})
}

func trustedWorkflowJobFromContext(ctx context.Context, pool model.PoolName, request model.AllocationRequest) bool {
	trust, ok := ctx.Value(trustedWorkflowJobKey{}).(trustedWorkflowJob)
	return ok && trust.pool == pool && trust.jobID > 0 && request.WorkflowJobID == trust.jobID &&
		strings.EqualFold(trust.repository, request.TargetRepository)
}

// checkTrustedWorkflowJob gates launch, not GitHub execution assignment. The
// registered runner still has shared webhook labels; execution binding requires
// GitHub-enforced workflow restrictions or allocation-specific routing.
func (h *githubWebhookHandler) checkTrustedWorkflowJob(ctx context.Context, pool model.PoolConfig, repository string, payload workflowJobPayload) (string, error) {
	owner, repo, valid := strings.Cut(repository, "/")
	if !valid || owner == "" || repo == "" || strings.Contains(repo, "/") ||
		payload.WorkflowJob.ID <= 0 || payload.WorkflowJob.RunID <= 0 {
		return "workflow_metadata_mismatch", nil
	}
	getter, ok := h.opts.WorkflowJobs.(workflowJobGetter)
	if !ok || h.opts.WorkflowRun == nil || h.opts.WorkflowBranch == nil {
		return "", errors.New("trusted workflow metadata lookups are not configured")
	}
	job, err := getter.GetWorkflowJob(ctx, repository, payload.WorkflowJob.ID)
	if err != nil {
		return "", fmt.Errorf("read trusted workflow job: %w", err)
	}
	if job.ID != payload.WorkflowJob.ID || job.RunID != payload.WorkflowJob.RunID ||
		job.Status != "queued" || job.RunAttempt != 1 || job.HeadBranch != "main" ||
		!validWorkflowCommitSHA(job.HeadSHA) ||
		!maps.Equal(normalizeLabelSet(job.Labels), normalizeLabelSet(payload.WorkflowJob.Labels)) {
		return "workflow_metadata_mismatch", nil
	}
	run, err := h.opts.WorkflowRun(ctx, repository, job.RunID)
	if err != nil {
		return "", fmt.Errorf("read trusted workflow run: %w", err)
	}
	if run.ID != job.RunID || run.RunAttempt != 1 || run.HeadBranch != "main" || run.HeadSHA != job.HeadSHA ||
		!strings.EqualFold(run.HeadRepository, repository) {
		return "workflow_metadata_mismatch", nil
	}
	if !strings.EqualFold(run.Actor, owner) || !strings.EqualFold(run.TriggeringActor, owner) ||
		(len(h.opts.AllowedActors) > 0 && (!matchActor(run.Actor, h.opts.AllowedActors) || !matchActor(run.TriggeringActor, h.opts.AllowedActors))) {
		return "actor_not_allowed", nil
	}

	runPath, ref, hasRef := strings.Cut(run.Path, "@")
	// GitHub sometimes appends the ref; reject malformed refs or tags.
	if (hasRef && ref != "main" && ref != "refs/heads/main") ||
		(run.Event != "push" && run.Event != "workflow_dispatch") {
		return "workflow_not_allowed", nil
	}
	allowed := false
	for _, rule := range pool.WebhookWorkflowTrust.Rules {
		if strings.EqualFold(rule.Repository, repository) && rule.Path == runPath &&
			rule.Job == job.Name && rule.Event == run.Event {
			allowed = true
			break
		}
	}
	if !allowed {
		return "workflow_not_allowed", nil
	}
	branch, err := h.opts.WorkflowBranch(ctx, repository, "main")
	if err != nil {
		return "", fmt.Errorf("read protected workflow main branch: %w", err)
	}
	if branch.Name != "main" || !branch.Protected || branch.Commit.SHA != run.HeadSHA {
		return "workflow_main_not_protected_or_current", nil
	}
	return "", nil
}

func validWorkflowCommitSHA(sha string) bool {
	if len(sha) != 40 {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}
