package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTrustedWorkflowMetadataEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected read only, got %s", r.Method)
		}
		switch r.URL.Path {
		case "/repos/owner/repo/actions/jobs/99":
			_, _ = w.Write([]byte(`{"id":99,"run_id":7,"run_attempt":1,"name":"Canary","head_branch":"main","head_sha":"head","status":"queued","labels":["canary"]}`))
		case "/repos/owner/repo/actions/runs/7":
			_, _ = w.Write([]byte(`{"id":7,"run_attempt":1,"head_branch":"main","head_sha":"head","path":".github/workflows/canary.yml","event":"workflow_dispatch","head_repository":{"full_name":"owner/repo"},"actor":{"login":"owner"},"triggering_actor":{"login":"owner"}}`))
		case "/repos/owner/repo/branches/main":
			_, _ = w.Write([]byte(`{"name":"main","protected":true,"commit":{"sha":"head"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClient(func(context.Context) (string, error) { return "synthetic", nil }, nil).WithBaseURL(server.URL)
	job, err := client.GetWorkflowJob(context.Background(), "owner/repo", 99)
	if err != nil || job.ID != 99 || job.RunID != 7 || job.Name != "Canary" || job.RunAttempt != 1 ||
		job.HeadBranch != "main" || job.HeadSHA != "head" || job.Status != "queued" {
		t.Fatalf("job = %+v, error = %v", job, err)
	}
	run, err := client.GetWorkflowRun(context.Background(), "owner/repo", 7)
	if err != nil || run.ID != 7 || run.RunAttempt != 1 || run.HeadBranch != "main" || run.HeadSHA != "head" ||
		run.Path != ".github/workflows/canary.yml" || run.Event != "workflow_dispatch" ||
		run.HeadRepository != "owner/repo" || run.Actor != "owner" || run.TriggeringActor != "owner" {
		t.Fatalf("run = %+v, error = %v", run, err)
	}
	branch, err := client.GetWorkflowBranch(context.Background(), "owner/repo", "main")
	if err != nil || branch.Name != "main" || !branch.Protected || branch.Commit.SHA != "head" {
		t.Fatalf("branch = %+v, error = %v", branch, err)
	}
	if _, err := client.GetWorkflowBranch(context.Background(), "owner/repo", "missing"); err == nil {
		t.Fatal("missing branch must return an error")
	}
}
