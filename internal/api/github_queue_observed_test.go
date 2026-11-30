package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func queueMetrics(t *testing.T, q *observedQueue) map[string]float64 {
	t.Helper()
	r := prometheus.NewRegistry()
	r.MustRegister(q)
	f, err := r.Gather()
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]float64{}
	for _, family := range f {
		for _, m := range family.Metric {
			key := family.GetName()
			for _, l := range m.Label {
				if l.GetName() != "pool" {
					t.Fatalf("unexpected label %v", l)
				}
				key += "/" + l.GetValue()
			}
			if m.Gauge != nil {
				result[key] = m.GetGauge().GetValue()
			} else {
				result[key] = m.GetCounter().GetValue()
			}
		}
	}
	return result
}

func TestQueueObservationsSurvivePartialAndFailedReconcileUntilAssignment(t *testing.T) {
	ctx := context.Background()
	s := newServiceWithConfig(webhookFullPool)
	now := time.Unix(11_000, 0)
	s.now = func() time.Time { return now }
	const repo = "example-owner/home"
	s.cfg.GitHub.Scope = model.GitHubScope{Type: model.GitHubScopeOwner, Owner: "example-owner", Repository: "home"}
	server := newTestServer(t, s)
	jobs := queuedJob(77, 501)
	jobs[0].CreatedAt = now.Add(-10 * time.Minute)
	l := &fakeWorkflowJobLister{
		repos: []string{repo},
		runs:  map[string][]int64{repo: {77}},
		jobs:  map[string][]github.WorkflowJob{"77": jobs},
	}
	server.SetGitHubWebhook(GitHubWebhookOptions{WorkflowJobs: l})
	q := &server.githubWebhook.metrics.queue
	const fullCount = "uecb_github_queue_observed_jobs/full"
	const fullCreated = "uecb_github_queue_oldest_observed_created_timestamp_seconds/full"
	const fullSeen = "uecb_github_queue_oldest_observed_last_seen_timestamp_seconds/full"
	const complete = "uecb_github_queue_recent_scan_complete"
	const lastComplete = "uecb_github_queue_recent_scan_last_complete_timestamp_seconds"

	if _, err := server.ReconcileQueuedGitHubJobs(ctx); err != nil {
		t.Fatal(err)
	}
	m := queueMetrics(t, q)
	if m[fullCount] != 1 || m[fullCreated] != float64(jobs[0].CreatedAt.Unix()) || m[fullSeen] != float64(now.Unix()) ||
		m[complete] != 1 || m[lastComplete] != float64(now.Unix()) {
		t.Fatalf("initial: %v", m)
	}
	good := m[lastComplete]

	// No new observations in a truncated or failed scan, but prior evidence stays.
	for _, failure := range []error{github.ErrPageCapReached, errors.New("offline")} {
		now = now.Add(time.Minute)
		l.err = failure
		l.runs[repo] = nil
		_, _ = server.ReconcileQueuedGitHubJobs(ctx)
		later := queueMetrics(t, q)
		if later[fullCount] != 1 || later[fullCreated] != m[fullCreated] || later[fullSeen] != m[fullSeen] ||
			later[complete] != 0 || later[lastComplete] != good {
			t.Fatalf("%v: %v", failure, later)
		}
	}

	// A genuine GitHub assignment clears queue demand even if the broker's
	// Claim cannot match the runner. A subsequent stale listing must not resurrect it.
	var assigned workflowJobPayload
	assigned.Action = "in_progress"
	assigned.Repository.FullName = repo
	assigned.WorkflowJob.ID = 501
	assigned.WorkflowJob.RunnerName = "external"
	if _, _, err := server.githubWebhook.process(ctx, assigned); err != nil {
		t.Fatal(err)
	}
	server.githubWebhook.observeWorkflowJob(repo, jobs[0], now)
	m = queueMetrics(t, q)
	if m[fullCount] != 0 || m[fullCreated] != 0 || m[fullSeen] != 0 {
		t.Fatalf("assignment: %v", m)
	}
}

func TestQueueObservationsStayBoundedWithoutDroppingKnownWait(t *testing.T) {
	now := time.Unix(10_000, 0)
	q := &observedQueue{now: func() time.Time { return now }}
	for i := 1; i <= observedQueueLimit+2; i++ {
		q.queued(int64(i), model.PoolFull, now.Add(-time.Minute), now)
	}
	m := queueMetrics(t, q)
	if m["uecb_github_queue_observation_saturated"] != 1 || m["uecb_github_queue_observed_jobs/full"] != observedQueueLimit {
		t.Fatal(fmt.Sprint(m))
	}
	q.assigned(1, now.Add(time.Second))
	q.queued(1, model.PoolFull, now.Add(-time.Minute), now)
	q.queued(observedQueueLimit+2, model.PoolFull, now.Add(-time.Minute), now)
	if len(q.jobs) != observedQueueLimit || q.jobs[1].pool != "" {
		t.Fatalf("settled eviction: len=%d", len(q.jobs))
	}
}

func TestStaleOldestDoesNotHideFreshQueueAndExpiresWithoutRecovery(t *testing.T) {
	now := time.Unix(100_000, 0)
	q := &observedQueue{now: func() time.Time { return now }}
	staleCreated, freshCreated := now.Add(-40*time.Minute), now.Add(-20*time.Minute)
	q.queued(1, model.PoolFull, staleCreated, now.Add(-10*time.Minute))
	q.queued(2, model.PoolFull, freshCreated, now)
	q.scan(false, now)
	m := queueMetrics(t, q)
	const oldest = "uecb_github_queue_oldest_observed_created_timestamp_seconds/full"
	const freshOldest = "uecb_github_queue_oldest_fresh_created_timestamp_seconds/full"
	const stale = "uecb_github_queue_stale_observed_jobs/full"
	const count = "uecb_github_queue_observed_jobs/full"
	const expired = "uecb_github_queue_observations_expired_total"
	if m[count] != 2 || m[stale] != 1 || m[oldest] != float64(staleCreated.Unix()) ||
		m[freshOldest] != float64(freshCreated.Unix()) || m[expired] != 0 {
		t.Fatalf("fresh/stale: %v", m)
	}
	now = now.Add(observedQueueTTL - 9*time.Minute)
	m = queueMetrics(t, q)
	if m[count] != 1 || m[stale] != 1 || m[expired] != 1 || m[freshOldest] != 0 {
		t.Fatalf("old TTL: %v", m)
	}
	now = now.Add(10 * time.Minute)
	m = queueMetrics(t, q)
	if m[count] != 0 || m[expired] != 2 || m["uecb_github_queue_recent_scan_complete"] != 0 {
		t.Fatalf("after TTL, still unknown: %v", m)
	}
}

func TestQueueExpiryFreesSaturatedTracker(t *testing.T) {
	now := time.Unix(100_000, 0)
	q := &observedQueue{now: func() time.Time { return now }}
	for id := 1; id <= observedQueueLimit+1; id++ {
		q.queued(int64(id), model.PoolFull, now, now)
	}
	now = now.Add(observedQueueTTL + time.Second)
	q.queued(observedQueueLimit+2, model.PoolFull, now, now)
	m := queueMetrics(t, q)
	if m["uecb_github_queue_observed_jobs/full"] != 1 ||
		m["uecb_github_queue_observations_expired_total"] != observedQueueLimit ||
		m["uecb_github_queue_observation_saturated"] != 0 {
		t.Fatalf("full TTL: %v", m)
	}
}
