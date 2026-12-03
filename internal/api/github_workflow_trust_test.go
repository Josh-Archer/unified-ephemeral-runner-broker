package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type trustedWorkflowTestGetter struct {
	fakeWorkflowJobLister
	job github.WorkflowJob
	err error
}

func (m *trustedWorkflowTestGetter) GetWorkflowJob(context.Context, string, int64) (github.WorkflowJob, error) {
	return m.job, m.err
}

func TestTrustedWebhookAdmissionUsesAuthoritativeMetadata(t *testing.T) {
	const repo = "my-org/home"
	const path = ".github/workflows/protected-canary.yml"
	const jobName = "Protected Home check"
	sha := strings.Repeat("a", 40)
	type fixture struct {
		getter                *trustedWorkflowTestGetter
		run                   github.WorkflowRun
		branch                github.WorkflowBranch
		runError, branchError error
		payload               workflowJobPayload
	}
	for _, tc := range []struct {
		name   string
		mutate func(*fixture)
		want   string
	}{
		{"trusted exact job", nil, "allocated"},
		{"documented ref suffix", func(x *fixture) { x.run.Path += "@main" }, "allocated"},
		{"forged different workflow with same label", func(x *fixture) { x.run.Path = ".github/workflows/not-canary.yml" }, "workflow_not_allowed"},
		{"forged different job in same workflow", func(x *fixture) { x.getter.job.Name = "Not the trusted step" }, "workflow_not_allowed"},
		{"mismatched delivery run", func(x *fixture) { x.payload.WorkflowJob.RunID++ }, "workflow_metadata_mismatch"},
		{"untrusted label in authoritative job", func(x *fixture) { x.getter.job.Labels = []string{"self-hosted", "different"} }, "workflow_metadata_mismatch"},
		{"run identifier mismatch", func(x *fixture) { x.run.ID++ }, "workflow_metadata_mismatch"},
		{"fork", func(x *fixture) { x.run.HeadRepository = "external/home" }, "workflow_metadata_mismatch"},
		{"PR event", func(x *fixture) { x.run.Event = "pull_request_target" }, "workflow_not_allowed"},
		{"different allowed event type not in rule", func(x *fixture) { x.run.Event = "push" }, "workflow_not_allowed"},
		{"main not current", func(x *fixture) { x.branch.Commit.SHA = strings.Repeat("c", 40) }, "workflow_main_not_protected_or_current"},
		{"main not protected", func(x *fixture) { x.branch.Protected = false }, "workflow_main_not_protected_or_current"},
		{"not main", func(x *fixture) { x.run.HeadBranch = "feature" }, "workflow_metadata_mismatch"},
		{"tag path even with branch name", func(x *fixture) { x.run.Path += "@refs/tags/main" }, "workflow_not_allowed"},
		{"invalid double suffix", func(x *fixture) { x.run.Path += "@main@main" }, "workflow_not_allowed"},
		{"run retried", func(x *fixture) { x.run.RunAttempt = 2 }, "workflow_metadata_mismatch"},
		{"job retried", func(x *fixture) { x.getter.job.RunAttempt = 2 }, "workflow_metadata_mismatch"},
		{"unknown attempt", func(x *fixture) { x.getter.job.RunAttempt = 0 }, "workflow_metadata_mismatch"},
		{"different actor", func(x *fixture) { x.run.Actor = "another-actor" }, "actor_not_allowed"},
		{"different rerun actor", func(x *fixture) { x.run.TriggeringActor = "another-actor" }, "actor_not_allowed"},
		{"job no longer queued", func(x *fixture) { x.getter.job.Status = "completed" }, "workflow_metadata_mismatch"},
		{"job metadata unavailable", func(x *fixture) { x.getter.err = errors.New("lookup unavailable") }, "error"},
		{"run metadata unavailable", func(x *fixture) { x.runError = errors.New("lookup unavailable") }, "error"},
		{"branch metadata unavailable", func(x *fixture) { x.branchError = errors.New("lookup unavailable") }, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id, runID = 241, 165
			labels := []string{"self-hosted", "uecb-protected"}
			x := fixture{
				getter: &trustedWorkflowTestGetter{job: github.WorkflowJob{
					ID: id, RunID: runID, Status: "queued", Name: jobName, HeadBranch: "main",
					HeadSHA: sha, RunAttempt: 1, Labels: labels,
				}},
				run: github.WorkflowRun{ID: runID, Path: path, Event: "workflow_dispatch", HeadBranch: "main",
					HeadSHA: sha, RunAttempt: 1, HeadRepository: repo, Actor: "my-org", TriggeringActor: "my-org"},
				branch:  github.WorkflowBranch{Name: "main", Protected: true},
				payload: workflowJobPayload{Action: "queued"},
			}
			x.branch.Commit.SHA = sha
			x.payload.Repository.FullName = repo
			x.payload.WorkflowJob.ID, x.payload.WorkflowJob.RunID, x.payload.WorkflowJob.Labels = id, runID, labels
			if tc.mutate != nil {
				tc.mutate(&x)
			}
			service := newServiceWithConfig(func(pool *model.PoolConfig) {
				if pool.Name == model.PoolFull {
					pool.WebhookLabels = labels
					pool.WebhookRepositories = []string{repo}
					pool.WebhookWorkflowTrust = &model.WebhookWorkflowTrust{Rules: []model.WebhookWorkflowRule{{
						Repository: repo, Path: path, Job: jobName, Event: "workflow_dispatch",
					}}}
				}
			})
			server := newTestServer(t, service)
			server.SetGitHubWebhook(GitHubWebhookOptions{
				WorkflowJobs:   x.getter,
				WorkflowRun:    func(context.Context, string, int64) (github.WorkflowRun, error) { return x.run, x.runError },
				WorkflowBranch: func(context.Context, string, string) (github.WorkflowBranch, error) { return x.branch, x.branchError },
				AllowedActors:  []string{"my-org", "another-actor"},
			})
			got, status, err := server.githubWebhook.process(context.Background(), x.payload)
			_, found := service.findByWorkflowJobID(id)
			switch tc.want {
			case "allocated":
				if err != nil || status != http.StatusAccepted || !found || got["status"] != tc.want {
					t.Fatalf("allocation = %v, status = %d, error = %v, stored = %t", got, status, err, found)
				}
			case "error":
				if err == nil || found {
					t.Fatalf("metadata failure did not fail closed: %v, %t", err, found)
				}
			default:
				if err != nil || found || got["reason"] != tc.want {
					t.Fatalf("wanted %q, got %v, error = %v, stored = %t", tc.want, got, err, found)
				}
			}
		})
	}
}

func TestTrustedWebhookPoolRequiresAnInternalAdmission(t *testing.T) {
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name == model.PoolFull {
			pool.WebhookWorkflowTrust = &model.WebhookWorkflowTrust{}
		}
	})
	req := model.AllocationRequest{Pool: model.PoolFull, WorkflowJobID: 12, TargetRepository: "my-org/home"}
	ctx := context.Background()
	for _, candidate := range []context.Context{
		ctx,
		withTrustedWorkflowJob(ctx, model.PoolLite, 12, "my-org/home"),
		withTrustedWorkflowJob(ctx, model.PoolFull, 13, "my-org/home"),
		withTrustedWorkflowJob(ctx, model.PoolFull, 12, "my-org/other"),
	} {
		_, err := service.Allocate(candidate, req)
		if err == nil || !strings.Contains(err.Error(), "admitted trusted webhook job") {
			t.Fatalf("API or wrongly bound authorization passed: %v", err)
		}
	}
}
