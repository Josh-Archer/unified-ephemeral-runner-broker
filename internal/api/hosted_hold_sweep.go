package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
)

const (
	// hostedHoldSweepMinAge leaves a fresh hold to its completed event.
	hostedHoldSweepMinAge = 2 * time.Minute
	// hostedHoldRecheckAfter spaces GitHub lookups of a hold that is still
	// running, so a long hosted job costs one call per interval.
	hostedHoldRecheckAfter = 5 * time.Minute
	// hostedHoldSweepCalls caps the sweep's GitHub calls per reconcile cycle.
	hostedHoldSweepCalls   = 10
	hostedHoldSweepTimeout = 10 * time.Second
)

// hostedHoldSweepState remembers when each hold was last checked at GitHub.
type hostedHoldSweepState struct {
	mu      sync.Mutex
	checked map[string]time.Time
}

// sweepHostedHolds releases hosted holds whose job GitHub reports as
// completed or no longer has. A hold is released on its completed webhook,
// but that event can be lost: a failed delivery is not redelivered, a full
// worker queue answers 503, a restart drops queued work, and a completed
// event that overtakes its queued event leaves the later hold behind. Without
// this sweep each lost event blocks a fleet slot until the hold expires.
// It runs on the leader inside the queued-job reconcile and stops at its own
// call cap or the rate-limit floor. Any other lookup error keeps the hold.
func (h *githubWebhookHandler) sweepHostedHolds(ctx context.Context) (int, error) {
	if h.service.cfg.Broker.MaxConcurrentRunners <= 0 || h.service.store == nil {
		return 0, nil
	}
	getter, ok := h.opts.WorkflowJobs.(workflowJobGetter)
	if !ok || getter == nil {
		return 0, nil
	}
	if !h.hostedSweep.mu.TryLock() {
		return 0, nil
	}
	defer h.hostedSweep.mu.Unlock()

	holds, err := h.service.store.ListHostedHolds()
	if err != nil {
		return 0, err
	}
	h.metrics.hostedHolds.Set(float64(len(holds)))
	now := h.service.now()
	live := make(map[string]struct{}, len(holds))
	for _, hold := range holds {
		live[hold.Key] = struct{}{}
	}
	if h.hostedSweep.checked == nil {
		h.hostedSweep.checked = map[string]time.Time{}
	}
	for key := range h.hostedSweep.checked {
		if _, ok := live[key]; !ok {
			delete(h.hostedSweep.checked, key)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, hostedHoldSweepTimeout)
	defer cancel()
	budget := newCycleBudget(h.opts.WorkflowJobs, func() time.Time { return h.service.now() })
	released := 0
	for _, hold := range holds {
		if now.Sub(hold.CreatedAt) < hostedHoldSweepMinAge {
			continue
		}
		if last, ok := h.hostedSweep.checked[hold.Key]; ok && now.Sub(last) < hostedHoldRecheckAfter {
			continue
		}
		if err := budget.take(ctx, hostedHoldSweepCalls); err != nil {
			break
		}
		h.hostedSweep.checked[hold.Key] = now
		job, err := getter.GetWorkflowJob(ctx, hold.Repository, hold.JobID)
		var status *github.StatusError
		switch {
		case err == nil && job.Status == "completed":
		case errors.As(err, &status) && status.Code == http.StatusNotFound:
		case err != nil:
			log.Printf("hosted fallback: check job %d on %s: %v; keeping its fleet slot", hold.JobID, hold.Repository, err)
			continue
		default:
			continue
		}
		ok, err := h.service.ReleaseHostedWorkflowJob(hold.Repository, hold.JobID)
		if err != nil {
			return released, err
		}
		if ok {
			released++
			delete(h.hostedSweep.checked, hold.Key)
			log.Printf("hosted fallback: job %d on %s finished without a completed event; released its fleet slot", hold.JobID, hold.Repository)
		}
	}
	if released > 0 {
		h.metrics.hostedHolds.Sub(float64(released))
	}
	return released, nil
}
