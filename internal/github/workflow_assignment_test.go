package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBoundAssignmentUsesLinkedActionsCheckOnly(t *testing.T) {
	const expected = "04b4df55-e6b5-57e2-9d48-c1a2faa34219"
	for _, tcase := range []struct {
		name   string
		change func(*WorkflowJob, map[string]any)
		fail   bool
	}{
		{"linked check", nil, false},
		{"missing link", func(j *WorkflowJob, _ map[string]any) { j.CheckRunURL = "" }, true},
		{"foreign link", func(j *WorkflowJob, _ map[string]any) {
			j.CheckRunURL = "https://outside.invalid/repos/sample/service/check-runs/18"
		}, true},
		{"different check", func(_ *WorkflowJob, c map[string]any) { c["id"] = 17 }, true},
		{"another app", func(_ *WorkflowJob, c map[string]any) { c["app"] = map[string]any{"slug": "other-app"} }, true},
		{"different source", func(_ *WorkflowJob, c map[string]any) { c["head_sha"] = "other" }, true},
		{"different name", func(_ *WorkflowJob, c map[string]any) { c["name"] = "unrelated" }, true},
		{"missing identity", func(_ *WorkflowJob, c map[string]any) { delete(c, "external_id") }, true},
		{"empty UUID", func(_ *WorkflowJob, c map[string]any) { c["external_id"] = "00000000-0000-0000-0000-000000000000" }, true},
		{"ambiguous syntax", func(_ *WorkflowJob, c map[string]any) { c["external_id"] = "{" + expected + "}" }, true},
		{"completed job", func(j *WorkflowJob, _ map[string]any) { j.Status = "completed" }, true},
		{"rerun", func(j *WorkflowJob, _ map[string]any) { j.RunAttempt = 2 }, true},
	} {
		t.Run(tcase.name, func(t *testing.T) {
			job := WorkflowJob{ID: 7, Status: "queued", RunAttempt: 1, Name: "Test", HeadSHA: "abc"}
			check := map[string]any{"id": 18, "name": job.Name, "head_sha": job.HeadSHA, "external_id": expected, "app": map[string]any{"slug": "github-actions"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("non-read request")
				}
				switch r.URL.Path {
				case "/repos/sample/service/actions/jobs/7":
					_ = json.NewEncoder(w).Encode(job)
				case "/repos/sample/service/check-runs/18":
					_ = json.NewEncoder(w).Encode(check)
				default:
					t.Errorf("unexpected URL: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			job.CheckRunURL = fmt.Sprintf("%s/repos/sample/service/check-runs/18", server.URL)
			if tcase.change != nil {
				tcase.change(&job, check)
			}
			c := NewClient(func(context.Context) (string, error) { return "synthetic", nil }, nil).WithBaseURL(server.URL)
			got, err := c.WorkflowJobAssignmentID(context.Background(), "sample/service", 7)
			if (err != nil) != tcase.fail || (!tcase.fail && got != expected) || (tcase.fail && got != "") {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}
