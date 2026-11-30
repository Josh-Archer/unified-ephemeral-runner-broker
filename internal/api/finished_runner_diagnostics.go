package api

import (
	"context"
	"strconv"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// Log one bounded observation during the existing active allocation cleanup;
// do not re-emit diagnostics when an already-terminal allocation is revisited.
func logFinishedRunnerDiagnostics(ctx context.Context, backendName model.BackendName, runner backend.FinishedRunner, status model.AllocationStatus) {
	d := runner.Diagnostics
	if !runner.Failed || d == nil {
		return
	}
	fields := map[string]string{
		"allocation_id": allocationIDLabel(status.ID),
		"pool":          string(status.Pool),
		"backend":       string(backendName),
		"pod_phase":     d.PodPhase,
		"pod_reason":    d.PodReason,
		"claim_seen":    strconv.FormatBool(status.IsClaimed()),
	}
	if d.Node != "" {
		fields["node"] = d.Node
	}
	// An allocation and the job that originally requested it are not always
	// the runner execution that GitHub actually assigned.
	if id := executionJob(status); id > 0 {
		fields["workflow_job_id"] = strconv.FormatInt(id, 10)
	}
	if d.RequestedWorkflowJobID > 0 {
		fields["requested_workflow_job_id"] = strconv.FormatInt(d.RequestedWorkflowJobID, 10)
	}
	if id, err := strconv.ParseInt(runner.Metadata["github_runner_id"], 10, 64); err == nil && id > 0 {
		fields["github_runner_id"] = strconv.FormatInt(id, 10)
	}
	for role, c := range map[string]backend.RunnerContainerDiagnostics{"runner": d.Runner, "dind": d.Dind} {
		if c.State == "" {
			continue
		}
		fields[role+"_state"] = c.State
		fields[role+"_reason"] = c.Reason
		if c.ImageDigest != "" {
			fields[role+"_image_digest"] = c.ImageDigest
		}
		if c.ExitCode != nil {
			fields[role+"_exit_code"] = strconv.Itoa(*c.ExitCode)
		}
	}
	logAllocationEvent(ctx, "runner_exit_diagnostics", fields)
}
