package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// TestRunAdmitCacheEvictsExpiredDecisions guards against the run-admission
// cache growing by one entry per workflow run for the life of the process.
// Every queued job with rejectForks/allowedActors set calls
// rememberRunDecision; entries expire after 1m (allowed) or 10m
// (actor_not_allowed) but were never deleted.
func TestRunAdmitCacheEvictsExpiredDecisions(t *testing.T) {
	service := newServiceWithConfig(nil)
	clock := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return clock }
	h := &githubWebhookHandler{service: service}

	const runs = 20000
	for i := int64(1); i <= runs; i++ {
		reason := ""
		if i%10 == 0 {
			reason = "actor_not_allowed"
		}
		h.rememberRunDecision("o/r", i, reason)
		// One new run every 3s: about 1,200 runs/hour, 20k runs in ~17h.
		clock = clock.Add(3 * time.Second)
	}

	h.admitMu.Lock()
	size := len(h.admitCache)
	h.admitMu.Unlock()
	// Live entries: ~20 allowed (1m TTL) + ~20 rejected (10m TTL); allow
	// the amortized sweep threshold on top.
	if size > 2*admitCacheSweepFloor {
		t.Fatalf("admitCache holds %d entries after %d runs; expired decisions are never evicted", size, runs)
	}

	// Live decisions must survive a sweep.
	h.rememberRunDecision("o/r", runs+1, "actor_not_allowed")
	h.noteRunQueuedSince("o/r", runs+1, clock.Add(-time.Hour))
	for i := int64(runs + 2); i < runs+2+3*admitCacheSweepFloor; i++ {
		h.rememberRunDecision("o/r", i, "")
	}
	decision, ok := h.cachedRunDecision("o/r", runs+1)
	if !ok || decision.reason != "actor_not_allowed" || !decision.queuedSince.Equal(clock.Add(-time.Hour)) {
		t.Fatalf("live decision lost by sweep: %+v ok=%v", decision, ok)
	}
}

// TestGitHubWebhookAdmitCacheStaysBoundedOverSignedDeliveries drives the real
// signed POST /webhooks/github path with allowedActors set: thousands of
// rejected runs over simulated hours must not accumulate cache entries, and a
// still-live rejection must keep skipping the GetWorkflowRun lookup.
func TestGitHubWebhookAdmitCacheStaysBoundedOverSignedDeliveries(t *testing.T) {
	h := newWebhookHarness(t, true)
	h.service.cfg.GitHub.Scope = model.GitHubScope{Type: model.GitHubScopeOwner, Owner: "example-owner"}
	clock := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	h.service.now = func() time.Time { return clock }
	lookups := 0
	h.server.githubWebhook.opts.AllowedActors = []string{"example-owner"}
	h.server.githubWebhook.opts.WorkflowRun = func(_ context.Context, repo string, runID int64) (github.WorkflowRun, error) {
		lookups++
		return github.WorkflowRun{HeadRepository: repo, Actor: "outsider", TriggeringActor: "outsider"}, nil
	}
	body := func(jobID, runID int64) string {
		b := repoJobBody("queued", jobID, "example-owner/questkit", "self-hosted", "uecb-full")
		return strings.Replace(b, fmt.Sprintf(`"id":%d,`, jobID), fmt.Sprintf(`"id":%d,"run_id":%d,`, jobID, runID), 1)
	}

	const runs = 3000
	for runID := int64(1); runID <= runs; runID++ {
		rec := h.send("workflow_job", fmt.Sprintf("d%d", runID), body(10000+runID, runID))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("run %d: status %d %s", runID, rec.Code, rec.Body)
		}
		clock = clock.Add(30 * time.Second) // 3000 runs over 25h
	}
	if h.activeCount() != 0 {
		t.Fatalf("rejected actors must not allocate; active=%d", h.activeCount())
	}
	if lookups != runs {
		t.Fatalf("lookups=%d want %d", lookups, runs)
	}
	wh := h.server.githubWebhook
	wh.admitMu.Lock()
	size := len(wh.admitCache)
	wh.admitMu.Unlock()
	if size > 2*admitCacheSweepFloor {
		t.Fatalf("admitCache holds %d entries after %d rejected runs", size, runs)
	}

	// A second job of the last (still cached) run is rejected from cache.
	rec := h.send("workflow_job", "again", body(20000, runs))
	if rec.Code != http.StatusAccepted || lookups != runs {
		t.Fatalf("cached rejection: status %d lookups=%d want %d", rec.Code, lookups, runs)
	}
	if _, ok := h.service.findByWorkflowJobID(20000); ok {
		t.Fatal("cached actor_not_allowed run must not allocate")
	}
}
