package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
)

// hostedJobGetter answers GetWorkflowJob from a per-job table.
type hostedJobGetter struct {
	fakeWorkflowJobLister
	mu     sync.Mutex
	status map[int64]string
	errs   map[int64]error
	gets   map[int64]int
}

func (g *hostedJobGetter) GetWorkflowJob(_ context.Context, _ string, jobID int64) (github.WorkflowJob, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gets == nil {
		g.gets = map[int64]int{}
	}
	g.gets[jobID]++
	if err := g.errs[jobID]; err != nil {
		return github.WorkflowJob{}, err
	}
	return github.WorkflowJob{ID: jobID, Status: g.status[jobID]}, nil
}

func (g *hostedJobGetter) calls(jobID int64) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gets[jobID]
}

func hostedSweepHarness(t *testing.T) (*webhookHarness, *hostedJobGetter, func(time.Duration)) {
	t.Helper()
	h := hostedFallbackHarness(t, 4)
	now := time.Now()
	var clockMu sync.Mutex
	h.service.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}
	getter := &hostedJobGetter{
		fakeWorkflowJobLister: fakeWorkflowJobLister{repos: []string{"my-org/home"}, runs: map[string][]int64{}, jobs: map[string][]github.WorkflowJob{}},
		status:                map[int64]string{},
		errs:                  map[int64]error{},
	}
	h.server.githubWebhook.opts.WorkflowJobs = getter
	return h, getter, advance
}

// A completed event that overtakes its queued event on the direct path is
// ignored, and the later queued event then holds a fleet slot that no webhook
// releases. The reconcile sweep asks GitHub and frees it.
func TestHostedHoldSweepReleasesHoldLeftByCompletedBeforeQueued(t *testing.T) {
	h, getter, advance := hostedSweepHarness(t)

	h.send("workflow_job", "c1", jobBody("completed", 7401, "success", "ubuntu-latest"))
	h.send("workflow_job", "q1", jobBody("queued", 7401, "", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 1 {
		t.Fatalf("fleet usage after out-of-order events = %d, want the leaked hold counted", got)
	}
	getter.status[7401] = "completed"

	// A fresh hold is left to its completed event.
	if _, err := h.server.ReconcileQueuedGitHubJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fleetUsed(t, h); got != 1 || getter.calls(7401) != 0 {
		t.Fatalf("fresh hold: fleet usage = %d, lookups = %d; want 1 and 0", got, getter.calls(7401))
	}

	advance(hostedHoldSweepMinAge + time.Second)
	if _, err := h.server.ReconcileQueuedGitHubJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fleetUsed(t, h); got != 0 {
		t.Fatalf("fleet usage after the sweep = %d, want 0", got)
	}
}

func TestHostedHoldSweepKeepsRunningAndUnreadableJobs(t *testing.T) {
	h, getter, advance := hostedSweepHarness(t)
	for i, id := range []int64{7501, 7502, 7503, 7504} {
		h.send("workflow_job", "q"+string(rune('a'+i)), jobBody("queued", id, "", "ubuntu-latest"))
	}
	getter.status[7501] = "in_progress"
	getter.status[7502] = "queued"
	getter.errs[7503] = &github.StatusError{Code: http.StatusNotFound, Message: "Not Found"}
	getter.errs[7504] = errors.New("connection reset")
	if got := fleetUsed(t, h); got != 4 {
		t.Fatalf("fleet usage = %d, want 4", got)
	}

	advance(hostedHoldSweepMinAge + time.Second)
	released, err := h.server.githubWebhook.sweepHostedHolds(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Only the job GitHub no longer has is released; a lookup error is not
	// proof the job finished.
	if released != 1 || fleetUsed(t, h) != 3 {
		t.Fatalf("released = %d, fleet usage = %d; want 1 and 3", released, fleetUsed(t, h))
	}

	// Running jobs are not looked up again before the recheck interval.
	if _, err := h.server.githubWebhook.sweepHostedHolds(context.Background()); err != nil {
		t.Fatal(err)
	}
	if getter.calls(7501) != 1 {
		t.Fatalf("running job looked up %d times inside the recheck interval, want 1", getter.calls(7501))
	}

	getter.status[7501] = "completed"
	delete(getter.errs, 7504)
	getter.status[7504] = "completed"
	advance(hostedHoldRecheckAfter)
	released, err = h.server.githubWebhook.sweepHostedHolds(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if released != 2 || fleetUsed(t, h) != 1 {
		t.Fatalf("released = %d, fleet usage = %d; want 2 and the still-queued job", released, fleetUsed(t, h))
	}
}

func TestHostedHoldSweepStopsAtCallCap(t *testing.T) {
	h, getter, advance := hostedSweepHarness(t)
	h.service.cfg.Broker.MaxConcurrentRunners = 64
	for id := int64(7600); id < 7600+hostedHoldSweepCalls+5; id++ {
		h.send("workflow_job", "q"+string(rune(id)), jobBody("queued", id, "", "ubuntu-latest"))
		getter.status[id] = "in_progress"
	}
	advance(hostedHoldSweepMinAge + time.Second)
	if _, err := h.server.githubWebhook.sweepHostedHolds(context.Background()); err != nil {
		t.Fatal(err)
	}
	total := 0
	for id := int64(7600); id < 7600+hostedHoldSweepCalls+5; id++ {
		total += getter.calls(id)
	}
	if total != hostedHoldSweepCalls {
		t.Fatalf("sweep made %d lookups, want the cap of %d", total, hostedHoldSweepCalls)
	}
}

func TestDrainGitHubWebhookWaitsForAcceptedDeliveries(t *testing.T) {
	h := hostedFallbackHarness(t, 2)
	h.send("workflow_job", "q1", jobBody("queued", 7701, "", "ubuntu-latest"))
	if err := h.server.DrainGitHubWebhook(context.Background()); err != nil {
		t.Fatalf("drain with nothing pending: %v", err)
	}

	// A delivery still being processed holds the drain until its deadline.
	h.server.githubWebhook.inflight.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.server.DrainGitHubWebhook(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain with a pending delivery = %v, want the deadline", err)
	}
	h.server.githubWebhook.inflight.Done()
	if err := h.server.DrainGitHubWebhook(context.Background()); err != nil {
		t.Fatalf("drain after the delivery finished: %v", err)
	}
	if err := (*Server)(nil).DrainGitHubWebhook(context.Background()); err != nil {
		t.Fatalf("drain without a webhook: %v", err)
	}
}
