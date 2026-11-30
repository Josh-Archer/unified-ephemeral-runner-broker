package api

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/kubernetes"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type diagnosticPodAPI struct {
	t         *testing.T
	logs      *bytes.Buffer
	pod       string
	deleted   bool
	deletions int
}

func (*diagnosticPodAPI) Namespace() string { return "arc-runners" }

func (k *diagnosticPodAPI) Do(_ context.Context, method, path string, _ any) (int, []byte, error) {
	switch {
	case method == http.MethodGet && strings.HasPrefix(path, "/api/v1/namespaces/arc-runners/pods?labelSelector="):
		pod := k.pod
		if k.deleted {
			pod = ""
		}
		return http.StatusOK, []byte(`{"items":[` + pod + `]}`), nil
	case method == http.MethodDelete && path == "/api/v1/namespaces/arc-runners/pods/uecb-runner-allocation-abc":
		if !strings.Contains(k.logs.String(), "event=runner_exit_diagnostics") {
			k.t.Error("exit diagnostic was not emitted before pod cleanup")
		}
		k.deleted = true
		k.deletions++
		return http.StatusNotFound, nil, nil
	default:
		return 0, nil, fmt.Errorf("unexpected API call %s %s", method, path)
	}
}

func TestReconcileKeepsSanitizedRunnerExitEvidenceAfterPodCleanup(t *testing.T) {
	cfg := inventoryConfig(t)
	var output bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(orig) })

	api := &diagnosticPodAPI{t: t, logs: &output, pod: `{
	 "metadata":{"name":"uecb-runner-allocation-abc",
	  "labels":{"app.kubernetes.io/managed-by":"unified-ephemeral-runner-broker","uecb.josh-archer.dev/backend":"arc","uecb.josh-archer.dev/pool":"full"},
	  "annotations":{"uecb.josh-archer.dev/allocation-id":"allocation-abc","uecb.josh-archer.dev/workflow-job-id":"123","uecb.josh-archer.dev/github-runner-id":"456","arbitrary":"DO_NOT_LOG_ANNOTATION"}},
	 "spec":{"nodeName":"homelabai","containers":[{"env":[{"name":"DO_NOT_LOG_ENV","value":"DO_NOT_LOG_VALUE"}]}]},
	 "status":{"phase":"Failed","reason":"DO_NOT_LOG_POD_REASON","message":"DO_NOT_LOG_POD_MESSAGE",
	  "containerStatuses":[{"name":"runner","imageID":"registry.invalid/DO_NOT_LOG_REGISTRY@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	   "state":{"terminated":{"reason":"OOMKilled","exitCode":137,"message":"DO_NOT_LOG_TERMINATION"}}},
	   {"name":"alien","imageID":"DO_NOT_LOG_ALIEN_IMAGE","state":{"waiting":{"reason":"DO_NOT_LOG_ALIEN_REASON"}}}],
	  "initContainerStatuses":[{"name":"dind","imageID":"DO_NOT_LOG_IMAGE","state":{"waiting":{"reason":"DO_NOT_LOG_WAITING","message":"DO_NOT_LOG_WAITING_MESSAGE"}}}]}
	}`}
	impl := kubernetes.NewNamed(cfg, api, nil, model.BackendARC)
	svc := NewService(cfg, backend.NewRegistry(impl), nil)
	now := time.Now()
	if err := svc.store.Save(model.AllocationStatus{
		ID: "allocation-abc", Pool: model.PoolFull, SelectedBackend: model.BackendARC,
		State: model.StateReady, ClaimedAt: &now, ExpiresAt: now.Add(time.Hour),
		Metadata: map[string]string{executionJobKey: "789", "namespace": "arc-runners", "unrelated": "DO_NOT_LOG_STATE"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := svc.ReconcileFinishedRunners(context.Background()); got != 1 || !api.deleted {
		t.Fatalf("want release with pod cleanup, got %d deleted=%v", got, api.deleted)
	}
	if got := svc.ReconcileFinishedRunners(context.Background()); got != 0 || api.deletions != 1 {
		t.Fatalf("inventory after cleanup should be empty; released=%d deletes=%d", got, api.deletions)
	}
	var lines []string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, "event=runner_exit_diagnostics") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("want one retained diagnostic, got %v", lines)
	}
	for _, field := range []string{
		"allocation_id=allocation-abc", "backend=arc", "claim_seen=true", "node=homelabai",
		"workflow_job_id=789", "requested_workflow_job_id=123", "github_runner_id=456",
		"pod_phase=Failed", "pod_reason=unknown", "runner_state=terminated", "runner_reason=OOMKilled",
		"runner_exit_code=137", "runner_image_digest=sha256:" + strings.Repeat("a", 64),
		"dind_state=waiting", "dind_reason=unknown",
	} {
		if !strings.Contains(lines[0], " "+field) {
			t.Errorf("missing %q in diagnostic %s", field, lines[0])
		}
	}
	if strings.Contains(output.String(), "DO_NOT_LOG") {
		t.Error("arbitrary data leaked into broker logs")
	}
}
