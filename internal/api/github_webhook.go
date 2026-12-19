package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	maxGitHubWebhookBody = 26 << 20 // GitHub caps payloads at 25 MB.
	deliveryTTL          = 24 * time.Hour
	maxTrackedDeliveries = 50000

	inboxBatch  = 50
	inboxMaxAge = 24 * time.Hour // older queued jobs are useless; drop them
)

// inboxLease is the retry delay for a failed inbox delivery (var for tests).
var inboxLease = 30 * time.Second

// GitHubWebhookOptions wires the inbound GitHub webhook endpoint.
type GitHubWebhookOptions struct {
	// Secret returns the shared HMAC secret. It is called per request so a
	// rotated Kubernetes secret is picked up without a restart.
	Secret func(ctx context.Context) (string, error)
	// IsLeader reports whether this replica currently holds reconciliation
	// leadership. Nil means a single replica that always acts.
	IsLeader func(ctx context.Context) (bool, error)
	// Inbox is a durable queue shared by all replicas. A replica that is not
	// the leader persists the delivery here and acknowledges it; the leader
	// drains it (DrainGitHubWebhookInbox). Nil means non-leader deliveries are
	// rejected with 503, which is only safe for a single replica.
	Inbox store.WebhookInbox
	// WorkflowRun reads the run a queued job belongs to. It is required when
	// RejectForks or AllowedActors is set; a failed lookup fails the delivery
	// rather than allocating.
	WorkflowRun    func(ctx context.Context, repository string, runID int64) (github.WorkflowRun, error)
	WorkflowBranch func(context.Context, string, string) (github.WorkflowBranch, error)
	WorkflowJobs   interface {
		ListRepositories(context.Context, model.GitHubScope) ([]string, error)
		ListQueuedWorkflowRuns(context.Context, string, time.Time) ([]int64, error)
		ListWorkflowJobs(context.Context, string, int64) ([]github.WorkflowJob, error)
	}
	// RejectForks gives no runner to jobs whose run comes from another
	// repository (pull requests from forks).
	RejectForks bool
	// AllowedActors, when set, gives runners only to runs whose actor and
	// triggering actor are both listed.
	AllowedActors []string
}

type githubWebhookMetrics struct {
	received     *prometheus.CounterVec
	matched      *prometheus.CounterVec
	ignored      *prometheus.CounterVec
	enqueued     *prometheus.CounterVec
	expired      prometheus.Counter
	pageCap      *prometheus.CounterVec
	budget       prometheus.Counter
	skipped      *prometheus.CounterVec
	oldestQueued prometheus.Gauge
	hostedHolds  prometheus.Gauge
	queue        observedQueue
}

func newGitHubWebhookMetrics() *githubWebhookMetrics {
	m := &githubWebhookMetrics{
		received: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_github_webhook_events_received_total",
			Help: "GitHub webhook deliveries received with a valid signature, by event type.",
		}, []string{"event"}),
		matched: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_github_webhook_events_matched_total",
			Help: "workflow_job deliveries matched to a webhook-enabled pool and acted on.",
		}, []string{"pool", "action"}),
		ignored: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_github_webhook_events_ignored_total",
			Help: "GitHub webhook deliveries that were not acted on, by reason.",
		}, []string{"reason"}),
		enqueued: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_github_webhook_events_enqueued_total",
			Help: "workflow_job deliveries persisted to the shared inbox by a non-leader replica.",
		}, []string{"action"}),
		expired: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "uecb_github_webhook_inbox_expired_total",
			Help: "Webhook inbox deliveries discarded after exceeding the maximum processing age.",
		}),
		pageCap: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_github_reconcile_page_cap_total",
			Help: "Queued-job reconcile listings truncated at their page cap, by listing (repositories, runs or jobs); the oldest entries were skipped.",
		}, []string{"listing"}),
		budget: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "uecb_github_reconcile_budget_exhausted_total",
			Help: "Queued-job reconcile cycles stopped at the per-cycle GitHub API call budget; the next cycle resumes at the next repository.",
		}),
		skipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "uecb_reconcile_unit_skipped_total",
			Help: "Reconcile scan units skipped after reconcileRunMaxCutoffs consecutive deadline cutoffs, by unit (run: a run's job check; repo: a repository's queued-run listing).",
		}, []string{"unit"}),
		oldestQueued: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "uecb_github_reconcile_oldest_queued_job_seconds",
			Help: "Age in seconds of the oldest queued workflow job that matched a webhook pool during the last reconcile cycle. Zero when that cycle saw none.",
		}),
		hostedHolds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "uecb_hosted_fallback_holds_active",
			Help: "GitHub-hosted fallback jobs holding a slot against broker.maxConcurrentRunners, as of the last hosted-hold sweep.",
		}),
	}
	// Export the skip counter at 0 for both units so dashboards and alerts
	// see the series before the first skip.
	for _, unit := range []string{"run", "repo"} {
		m.skipped.WithLabelValues(unit)
	}
	return m
}

func (m *githubWebhookMetrics) register() {
	for _, c := range []prometheus.Collector{m.received, m.matched, m.ignored, m.enqueued, m.expired, m.pageCap, m.budget, m.skipped, m.oldestQueued, m.hostedHolds, &m.queue} {
		if err := prometheus.Register(c); err != nil {
			if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
				panic(err)
			}
		}
	}
}

// deliveryTracker remembers X-GitHub-Delivery GUIDs so redelivered events are
// acknowledged without acting twice. A GUID is claimed before processing and
// released again on failure so GitHub's redelivery can retry.
type deliveryTracker struct {
	mu   sync.Mutex
	seen map[string]time.Time // GUID -> expiry; zero time means in flight
	now  func() time.Time
}

func newDeliveryTracker() *deliveryTracker {
	return &deliveryTracker{seen: map[string]time.Time{}, now: time.Now}
}

// claim returns false when the delivery is in flight or already processed.
func (t *deliveryTracker) claim(guid string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if expiry, ok := t.seen[guid]; ok && (expiry.IsZero() || expiry.After(now)) {
		return false
	}
	if len(t.seen) >= maxTrackedDeliveries {
		for k, expiry := range t.seen {
			if !expiry.IsZero() && !expiry.After(now) {
				delete(t.seen, k)
			}
		}
	}
	t.seen[guid] = time.Time{}
	return true
}

func (t *deliveryTracker) done(guid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen[guid] = t.now().Add(deliveryTTL)
}

func (t *deliveryTracker) release(guid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.seen, guid)
}

type githubWebhookWork struct {
	payload workflowJobPayload
	guid    string
}

type githubWebhookHandler struct {
	opts       GitHubWebhookOptions
	service    *Service
	metrics    *githubWebhookMetrics
	deliveries *deliveryTracker
	reconcile  reconcileState
	// recentTimeout and deepTimeout override reconcileRecentTimeout and
	// reconcileDeepTimeout when > 0 (tests).
	recentTimeout time.Duration
	deepTimeout   time.Duration

	// Async ack path (uecb#201): GitHub's delivery timeout is 10s. Validate
	// and claim synchronously, then process on a single worker so queued and
	// completed events for the same job stay ordered.
	workCh   chan githubWebhookWork
	inflight sync.WaitGroup

	hostedSweep hostedHoldSweepState

	seenReposMu sync.Mutex
	admitMu     sync.Mutex
	admitCache  map[string]runAdmitDecision
	// admitSweepAt is the admitCache size that triggers the next sweep of
	// expired decisions (uecb#327).
	admitSweepAt int
	seenRepos    map[string]time.Time
}

// repoScanner walks the repository list round-robin. It keeps the repository
// whose runs are being processed and the next run position, so a cycle that
// runs out of budget resumes mid-repository instead of restarting it.
type repoScanner struct {
	cursor    int     // next repository index to list
	repo      string  // repository with runs still pending ("" when none)
	runs      []int64 // queued run ids listed for repo
	pos       int     // next index into runs
	remaining int     // repositories left in the current pass
}

// reconcileState carries scanner cursors, the deep-scan schedule and the
// cached repository list across reconcile cycles.
type reconcileState struct {
	mu       sync.Mutex
	recent   repoScanner
	deep     repoScanner
	lastDeep time.Time // when the last full deep pass completed
	deepOpen bool      // a deep pass started and has not covered every repo yet
	// deepOpenedAt is when the open deep pass started; a pass open longer
	// than reconcileDeepMaxOpen is restarted from a fresh repository count.
	deepOpenedAt time.Time
	// deepAllAges marks a deep pass opened while the allocation store was
	// empty (after a state reset): it lists every queued run regardless of
	// age instead of only reconcileRunWindow.
	deepAllAges bool
	// sawAllocations is true once a cycle saw a non-empty store, so a later
	// empty store (state reset) reopens the deep scan immediately.
	sawAllocations bool
	// lastDeepSpent is the deep scan's call count in the last cycle.
	lastDeepSpent                int64
	deferredRecent, deferredDeep deferredWorkflowJob
	// cutoffs counts consecutive deadline cutoffs per scan unit, keyed
	// "repo#runID@window" for a run's check and "repo@window" for a repo's
	// run listing (one count per scan); reset when that unit finishes.
	cutoffs  map[string]int
	repos    []string
	reposAt  time.Time
	reposTTL time.Duration // reconcileReposTTL, or reconcileTruncatedReposTTL for a capped listing
}

// SetGitHubWebhook enables POST /webhooks/github. Without it the route
// answers 404 so pools that do not opt in are unaffected.
func (s *Server) SetGitHubWebhook(opts GitHubWebhookOptions) {
	h := &githubWebhookHandler{
		opts:       opts,
		service:    s.service,
		metrics:    newGitHubWebhookMetrics(),
		deliveries: newDeliveryTracker(),
		workCh:     make(chan githubWebhookWork, 256),
	}
	h.metrics.queue.now = func() time.Time { return h.service.now() }
	go h.runWebhookWorker()
	s.githubWebhook = h
}

// WaitGitHubWebhookIdle blocks until every accepted delivery has finished
// processing. Tests use it after send() so assertions see store side effects.
func (s *Server) WaitGitHubWebhookIdle() {
	if s == nil || s.githubWebhook == nil {
		return
	}
	s.githubWebhook.inflight.Wait()
}

// DrainGitHubWebhook waits, up to ctx, for accepted deliveries to finish
// processing. Call it only after the HTTP server has shut down, so no new
// delivery can be accepted while it waits. Deliveries still pending when ctx
// ends are lost; the hosted-hold sweep and the queued-job reconcile recover
// their effects.
func (s *Server) DrainGitHubWebhook(ctx context.Context) error {
	if s == nil || s.githubWebhook == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.githubWebhook.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *githubWebhookHandler) runWebhookWorker() {
	for work := range h.workCh {
		func() {
			defer h.inflight.Done()
			ctx := context.Background()
			// Drain any non-leader inbox first so a completed event cannot
			// overtake the queued event it belongs to.
			if h.opts.IsLeader != nil {
				if _, err := h.drainInbox(ctx); err != nil {
					log.Printf("github webhook inbox drain failed: %v", err)
				}
			}
			_, _, err := h.process(ctx, work.payload)
			if err != nil {
				if work.guid != "" {
					h.deliveries.release(work.guid)
				}
				log.Printf("github webhook %s job=%d failed: %v", work.payload.Action, work.payload.WorkflowJob.ID, err)
				return
			}
			if work.guid != "" {
				h.deliveries.done(work.guid)
			}
		}()
	}
}

// workflowJobPayload is the subset of GitHub's workflow_job event we use.
type workflowJobPayload struct {
	Action      string `json:"action"`
	WorkflowJob struct {
		ID         int64     `json:"id"`
		RunID      int64     `json:"run_id"`
		RunnerName string    `json:"runner_name"`
		RunnerID   int64     `json:"runner_id"`
		CreatedAt  time.Time `json:"created_at"`
		StartedAt  time.Time `json:"started_at"`
		Labels     []string  `json:"labels"`
		Conclusion string    `json:"conclusion"`
	} `json:"workflow_job"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func (s *Server) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	h := s.githubWebhook
	if h == nil {
		s.writeError(w, http.StatusNotFound, errors.New("github webhook is not enabled"))
		return
	}
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	h.serve(s, w, r)
}

func (h *githubWebhookHandler) serve(s *Server, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxGitHubWebhookBody))
	if err != nil {
		h.metrics.ignored.WithLabelValues("unreadable_body").Inc()
		s.writeError(w, http.StatusBadRequest, errors.New("unable to read request body"))
		return
	}

	secret := ""
	if h.opts.Secret != nil {
		secret, err = h.opts.Secret(ctx)
	}
	if err != nil || secret == "" {
		log.Printf("github webhook secret unavailable: %v", err)
		h.metrics.ignored.WithLabelValues("secret_unavailable").Inc()
		s.writeError(w, http.StatusServiceUnavailable, errors.New("webhook secret unavailable"))
		return
	}
	signature := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	if signature == "" {
		h.metrics.ignored.WithLabelValues("missing_signature").Inc()
		s.writeError(w, http.StatusUnauthorized, errors.New("missing X-Hub-Signature-256"))
		return
	}
	if !validGitHubSignature(secret, body, signature) {
		h.metrics.ignored.WithLabelValues("invalid_signature").Inc()
		s.writeError(w, http.StatusUnauthorized, errors.New("invalid signature"))
		return
	}

	event := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	h.metrics.received.WithLabelValues(metricEventName(event)).Inc()
	if event != "workflow_job" {
		h.ignore(s, w, "unsupported_event")
		return
	}

	var payload workflowJobPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		h.metrics.ignored.WithLabelValues("invalid_payload").Inc()
		s.writeError(w, http.StatusBadRequest, errors.New("invalid workflow_job payload"))
		return
	}
	action := payload.Action
	if action != "queued" && action != "in_progress" && action != "completed" {
		h.ignore(s, w, "unsupported_action")
		return
	}
	if payload.WorkflowJob.ID == 0 {
		h.metrics.ignored.WithLabelValues("invalid_payload").Inc()
		s.writeError(w, http.StatusBadRequest, errors.New("workflow_job.id is required"))
		return
	}

	// Only the reconciliation leader acts. A non-leader persists the delivery
	// to the shared inbox so the leader processes it; GitHub does not retry
	// failed deliveries, so it must never be dropped.
	if h.opts.IsLeader != nil {
		leader, err := h.opts.IsLeader(ctx)
		if err != nil || !leader {
			h.enqueueForLeader(ctx, s, w, r, payload)
			return
		}
		// Inbox drain runs on the webhook worker so this handler returns fast.
	}

	guid := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if guid != "" {
		if !h.deliveries.claim(guid) {
			h.ignore(s, w, "duplicate_delivery")
			return
		}
	}

	// Ack within GitHub's 10s delivery window; allocation / finalize run on
	// the webhook worker afterward (uecb#201). Inbox drain moved into the
	// worker so a large backlog cannot stall this response.
	h.inflight.Add(1)
	select {
	case h.workCh <- githubWebhookWork{payload: payload, guid: guid}:
		s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	default:
		h.inflight.Done()
		if guid != "" {
			h.deliveries.release(guid)
		}
		h.metrics.ignored.WithLabelValues("queue_full").Inc()
		s.writeError(w, http.StatusServiceUnavailable, errors.New("webhook processing queue full"))
	}
}

func (h *githubWebhookHandler) enqueueForLeader(ctx context.Context, s *Server, w http.ResponseWriter, r *http.Request, payload workflowJobPayload) {
	if h.opts.Inbox == nil {
		h.metrics.ignored.WithLabelValues("not_leader").Inc()
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "ignored", "reason": "not_leader"})
		return
	}
	id := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	if id == "" {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		id = "generated-" + hex.EncodeToString(buf)
	}
	raw, err := json.Marshal(payload)
	if err == nil {
		err = h.opts.Inbox.EnqueueWebhook(ctx, id, raw)
	}
	if err != nil {
		log.Printf("github webhook enqueue failed job=%d: %v", payload.WorkflowJob.ID, err)
		h.metrics.ignored.WithLabelValues("enqueue_failed").Inc()
		s.writeError(w, http.StatusServiceUnavailable, errors.New("unable to queue webhook delivery"))
		return
	}
	h.metrics.enqueued.WithLabelValues(payload.Action).Inc()
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued", "reason": "not_leader"})
}

// drainInbox processes deliveries queued by non-leader replicas. A delivery
// that fails stays in the inbox and is retried after the lease expires.
func (h *githubWebhookHandler) drainInbox(ctx context.Context) (int, error) {
	if h.opts.Inbox == nil {
		return 0, nil
	}
	processed := 0
	for {
		batch, err := h.opts.Inbox.ClaimWebhooks(ctx, inboxBatch, inboxLease)
		if err != nil {
			return processed, err
		}
		if len(batch) == 0 {
			return processed, nil
		}
		for _, d := range batch {
			var payload workflowJobPayload
			if err := json.Unmarshal(d.Payload, &payload); err != nil {
				slog.Error("dropping undecodable GitHub webhook inbox delivery", "delivery_id", d.DeliveryID, "error", err)
			} else if time.Since(d.ReceivedAt) > inboxMaxAge {
				slog.Error("dropping expired GitHub webhook inbox delivery", "delivery_id", d.DeliveryID, "job_id", payload.WorkflowJob.ID, "attempts", d.Attempts, "age", time.Since(d.ReceivedAt))
				h.metrics.expired.Inc()
			} else {
				result, _, err := h.process(ctx, payload)
				if err != nil {
					log.Printf("github webhook inbox: delivery %s job=%d attempt=%d failed: %v", d.DeliveryID, payload.WorkflowJob.ID, d.Attempts, err)
					continue
				}
				// A completion can race ahead of its queued event. Keep it leased
				// for retry so a later drain can finalize the allocation.
				if payload.Action == "completed" && result["reason"] == "unknown_job" {
					continue
				}
			}
			if err := h.opts.Inbox.AckWebhook(ctx, d.ID); err != nil {
				return processed, err
			}
			processed++
		}
		if len(batch) < inboxBatch {
			return processed, nil
		}
	}
}

// DrainGitHubWebhookInbox processes queued webhook deliveries. Call it only on
// the leader; it is a no-op when the webhook or its inbox is not configured.
func (s *Server) DrainGitHubWebhookInbox(ctx context.Context) (int, error) {
	if s.githubWebhook == nil {
		return 0, nil
	}
	return s.githubWebhook.drainInbox(ctx)
}

// Reconcile bounds. Every cycle scans queued runs from the last
// reconcileRecentWindow; a deep pass over reconcileRunWindow runs at most every
// reconcileDeepInterval (a 24h-only window silently stranded jobs whose queued
// webhook was missed more than a day ago, home#4157). Each cycle spends at most
// reconcileCallBudget GitHub API calls and resumes round-robin at the next
// repository on the following cycle. The GitHub client also caps pages per
// listing, and the scan stops while the rate limit is nearly spent.
const (
	reconcileRunWindow    = 7 * 24 * time.Hour
	reconcileRecentWindow = time.Hour
	reconcileDeepInterval = 10 * time.Minute
	// reconcileDeepMaxOpen bounds how long one deep pass may stay open before
	// it is restarted, so a pass whose cursor stalls cannot keep the deep
	// scan from ever reopening (home#4206).
	reconcileDeepMaxOpen = time.Hour
	reconcileCallBudget  = 40
	// reconcileRecentReserve is the share of the budget held for the 1h scan
	// while a deep pass is open, so repositories the deep cursor has not
	// reached yet still get their recent queued runs checked every cycle.
	reconcileRecentReserve = 15
	// reconcileDeepReserve is the share of the budget guaranteed to an open
	// deep pass. The recent scan stops at reconcileCallBudget minus this, and
	// the deep scan always gets at least this many calls after the recent scan
	// finishes, even when a multi-page listing pushed the recent scan past its
	// limit (the client counts every page, so one listing can overshoot).
	reconcileDeepReserve = 15
	// reconcileRecentTimeout and reconcileDeepTimeout bound the two scans of
	// one cycle independently. Allocation calls into backends can hang
	// (home#4157); without a deadline one cycle held the reconcile lock and
	// the worker goroutine for many intervals, and a shared deadline let a
	// hung recent scan starve the deep scan. Together they stay under the
	// default 1m worker interval.
	reconcileRecentTimeout = 25 * time.Second
	reconcileDeepTimeout   = 25 * time.Second
	// reconcileRunMaxCutoffs is how many consecutive deadline cutoffs a run
	// gets before a scan skips past it, so a run that hangs every time
	// cannot park a scan cursor forever.
	reconcileRunMaxCutoffs = 3
	reconcileReposTTL      = 5 * time.Minute
	// reconcileTruncatedReposTTL is how long a repository list cut at its page
	// cap is reused, so a truncated listing is retried soon.
	reconcileTruncatedReposTTL = time.Minute
	reconcileRateLimitFloor    = 1000
	reconcileRateLimitBackof   = 5 * time.Minute
	// runAdmitCacheTTL avoids a second GetWorkflowRun for every queued job of
	// a run already checked in this cycle.
	runAdmitCacheTTL = time.Minute
	// actorNotAllowedCacheTTL keeps a disallowed run from spending
	// ListWorkflowJobs plus one GetWorkflowRun per queued job on every
	// cycle. Those runs stay queued, so an uncached reject starves older
	// allowlisted jobs once the 40-call budget is gone (home#4633). A
	// config change rolls the pod via checksum/broker-config, which drops
	// this cache.
	actorNotAllowedCacheTTL = 10 * time.Minute
	// admitCacheSweepFloor is the smallest admitCache size that triggers a
	// sweep of expired decisions. After a sweep the next threshold is twice
	// the surviving size (never below the floor), so eviction is amortized
	// O(1) per insert and the cache stays proportional to live decisions.
	admitCacheSweepFloor = 1024
)

// ErrReconcileRateLimited reports a reconcile pass skipped or cut short because
// the GitHub rate-limit remaining dropped below reconcileRateLimitFloor.
var ErrReconcileRateLimited = errors.New("queued job reconcile backing off: GitHub rate limit remaining below floor")

// apiCallCounter is implemented by github.Client; listers without it are
// charged one call per list request.
type apiCallCounter interface {
	APICalls() int64
}

type rateLimitReporter interface {
	RateLimit() (remaining int, reset time.Time, ok bool)
}

// reconcileRateLimited reports whether the lister's last observed rate limit
// is below the floor and its reset has not passed yet.
func reconcileRateLimited(lister any, now time.Time) bool {
	reporter, ok := lister.(rateLimitReporter)
	if !ok {
		return false
	}
	remaining, reset, known := reporter.RateLimit()
	if !known || remaining >= reconcileRateLimitFloor {
		return false
	}
	if reset.IsZero() {
		reset = now.Add(reconcileRateLimitBackof)
	}
	return now.Before(reset)
}

// ReconcileQueuedGitHubJobs discovers jobs whose queued webhook was missed.
// AllocateForWorkflowJob makes this safe to overlap with webhook delivery and
// repeated polls; live job allocations are never duplicated, while a job whose
// earlier allocation failed and is still queued is retried.
func (s *Server) ReconcileQueuedGitHubJobs(ctx context.Context) (int, error) {
	if s == nil || s.githubWebhook == nil || s.githubWebhook.opts.WorkflowJobs == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h := s.githubWebhook
	// Hosted holds come from webhooks for jobs outside every webhook pool,
	// so they are swept even when no queued-run scan is needed.
	if released, err := h.sweepHostedHolds(ctx); err != nil {
		log.Printf("hosted fallback: hold sweep: %v", err)
	} else if released > 0 {
		log.Printf("hosted fallback: hold sweep released %d fleet slots", released)
	}
	// Pools in scale-set allocate mode take demand from message statistics.
	// When every webhook pool is one of those, do not list queued runs at all.
	if !h.service.queuedReconcileNeeded() {
		return 0, nil
	}
	lister := h.opts.WorkflowJobs
	now := h.service.now()
	if reconcileRateLimited(lister, now) {
		h.metrics.queue.scan(false, now)
		return 0, ErrReconcileRateLimited
	}
	if !h.reconcile.mu.TryLock() {
		log.Printf("github reconcile: previous cycle still running; skipping this cycle")
		return 0, nil
	}
	defer h.reconcile.mu.Unlock()
	completeRecent := false
	defer func() { h.metrics.queue.scan(completeRecent, h.service.now()) }()
	state := &h.reconcile
	ctx = withRetryFailedWorkflowJob(ctx)
	budget := newCycleBudget(lister, func() time.Time { return h.service.now() })

	run := &reconcileRun{h: h, budget: budget}
	if rescued, err := run.rescueTerminalQueuedJobs(ctx, reconcileCallBudget/4); err != nil {
		if !errors.Is(err, errReconcileBudgetSpent) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrReconcileRateLimited) {
			return run.allocated, err
		}
	} else if rescued > 0 {
		log.Printf("github reconcile: rescued %d still-queued jobs with terminal allocations", rescued)
	}

	repos, err := h.reconcileRepositories(ctx, budget, now)
	if err != nil {
		return 0, err
	}
	if len(repos) == 0 {
		completeRecent = state.reposTTL == reconcileReposTTL
		state.recent, state.deep = repoScanner{}, repoScanner{}
		state.deepOpen, state.lastDeep = false, now
		return 0, nil
	}
	// An empty allocation store means the broker has no record of any
	// runner (fresh start or state reset, home#4206): every queued run may
	// be unserved, so the deep pass covers all ages and opens immediately
	// on the transition to empty.
	stateEmpty := len(h.service.store.List()) == 0
	stateReset := stateEmpty && state.sawAllocations
	if !stateEmpty {
		state.sawAllocations = true
	} else if stateReset {
		state.sawAllocations = false
	}
	forceDeep := stateReset
	if state.deepOpen && (stateReset || now.Sub(state.deepOpenedAt) >= reconcileDeepMaxOpen) {
		forceDeep = true
		log.Printf("github reconcile: restarting deep scan (open since %s, state reset=%v)", state.deepOpenedAt.UTC().Format(time.RFC3339), stateReset)
		state.deepOpen = false
		state.deep = repoScanner{}
	}
	if !state.deepOpen && (forceDeep || state.lastDeep.IsZero() || now.Sub(state.lastDeep) >= reconcileDeepInterval) {
		state.deepOpen = true
		state.deepOpenedAt = now
		state.deepAllAges = stateEmpty
		state.deep.repo, state.deep.runs, state.deep.pos = "", nil, 0
		state.deep.remaining = len(repos)
		log.Printf("github reconcile: deep scan reopened over %d repos (all ages=%v)", len(repos), state.deepAllAges)
	}

	priority, rest := splitPriorityRepos(repos, h.priorityRepositories())
	recentLimit := int64(reconcileCallBudget)
	if state.deepOpen {
		recentLimit = reconcileCallBudget - reconcileDeepReserve
	}
	// The recent scan always checks priority repositories first (the GitHub
	// scope repository, typically example-owner/home) so a lost webhook there
	// is recovered within one reconcile interval. It then visits each other
	// repository at most once per cycle.
	run.partial = state.recent.repo != ""
	state.recent.remaining = len(rest)
	recentDuration := h.timeout(h.recentTimeout, reconcileRecentTimeout)
	recentCtx, cancelRecent := context.WithTimeout(ctx, recentDuration)
	recentErr := run.resumeDeferred(recentCtx, &state.deferredRecent, recentLimit, recentDuration)
	if recentErr == nil && len(priority) > 0 {
		pri := repoScanner{remaining: len(priority)}
		recentErr = run.scan(recentCtx, &state.deferredRecent, recentDuration, &pri, priority, now.Add(-reconcileRecentWindow), reconcileRecentWindow, recentLimit)
	}
	if recentErr == nil && len(rest) > 0 {
		recentErr = run.scan(recentCtx, &state.deferredRecent, recentDuration, &state.recent, rest, now.Add(-reconcileRecentWindow), reconcileRecentWindow, recentLimit)
	}
	cancelRecent()
	completeRecent = recentErr == nil && !run.partial && state.reposTTL == reconcileReposTTL
	recentSpent := budget.spent()
	h.logScanStop("recent", recentErr, budget, recentSpent, state)

	// The deep scan runs whatever stopped the recent scan (budget, its
	// deadline, a hung backend), with its own deadline and call share. Only
	// the rate-limit floor or a cancelled parent context skip it.
	var deepErr error
	deepSpent := int64(0)
	if state.deepOpen && ctx.Err() == nil && !errors.Is(recentErr, ErrReconcileRateLimited) {
		deepDuration := h.timeout(h.deepTimeout, reconcileDeepTimeout)
		deepCtx, cancelDeep := context.WithTimeout(ctx, deepDuration)
		deepSince := now.Add(-reconcileRunWindow)
		if state.deepAllAges {
			deepSince = time.Time{} // every queued run, regardless of age
		}
		deepLimit := deepScanLimit(recentSpent)
		deepErr = run.resumeDeferred(deepCtx, &state.deferredDeep, deepLimit, deepDuration)
		if deepErr == nil {
			deepErr = run.scan(deepCtx, &state.deferredDeep, deepDuration, &state.deep, repos, deepSince, reconcileRunWindow, deepLimit)
		}
		cancelDeep()
		deepSpent = budget.spent() - recentSpent
		if deepErr == nil && state.deep.remaining <= 0 {
			state.deepOpen, state.lastDeep = false, now
		}
		h.logScanStop("deep", deepErr, budget, deepSpent, state)
	}
	h.reconcile.lastDeepSpent = deepSpent
	h.observeOldestQueued(run.oldestQueued)
	log.Printf("github reconcile: cycle done (%d API calls: recent %d, deep %d; deep open=%v at repo %d %q run %d, %d repos left; allocated=%d)",
		budget.spent(), recentSpent, deepSpent, state.deepOpen, state.deep.cursor, state.deep.repo, state.deep.pos, state.deep.remaining, run.allocated)
	for _, err := range []error{recentErr, deepErr} {
		if err != nil && !errors.Is(err, errReconcileBudgetSpent) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errReconcileAdmissionDeferred) {
			return run.allocated, err
		}
	}
	return run.allocated, run.firstErr
}

func (h *githubWebhookHandler) timeout(override, def time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	return def
}

func (h *githubWebhookHandler) logScanStop(name string, err error, budget *cycleBudget, spent int64, state *reconcileState) {
	switch {
	case errors.Is(err, errReconcileBudgetSpent):
		h.metrics.budget.Inc()
		log.Printf("github reconcile: %s scan stopped at its API call share (%d calls, cycle total %d, budget %d); recent resumes at repo %d, deep at repo %d %q run %d next cycle",
			name, spent, budget.spent(), reconcileCallBudget, state.recent.cursor, state.deep.cursor, state.deep.repo, state.deep.pos)
	case errors.Is(err, errReconcileAdmissionDeferred):
		log.Printf("github reconcile: %s scan deferred admission after %d calls; candidate is rechecked first next cycle", name, spent)
	case errors.Is(err, context.DeadlineExceeded):
		log.Printf("github reconcile: %s scan hit its deadline after %d calls; it resumes at the same repo and run next cycle", name, spent)
	}
}

// deepScanLimit is the cumulative call limit for the deep scan after the
// recent scan spent recentSpent calls: the rest of the budget, but never less
// than reconcileDeepReserve calls.
//
// Worst case a cycle therefore exceeds reconcileCallBudget: the recent scan
// can overshoot its share up to the page overshoot of its last list
// request, and the deep scan still gets reconcileDeepReserve calls on top, plus the page
// overshoot of its own last request. With the client page caps that is about
// 55 calls (40 + 15), a little more for very deep page caps. This is
// intended: the 1000-remaining rate-limit floor is the hard guard.
func deepScanLimit(recentSpent int64) int64 {
	limit := int64(reconcileCallBudget)
	if recentSpent+reconcileDeepReserve > limit {
		limit = recentSpent + reconcileDeepReserve
	}
	return limit
}

var errReconcileBudgetSpent = errors.New("reconcile API call budget spent")

// cycleBudget counts the GitHub API calls of one reconcile cycle and checks
// the per-cycle budget and the rate-limit floor before every call.
type cycleBudget struct {
	lister   any
	counter  apiCallCounter
	start    int64
	fallback int64
	now      func() time.Time
}

func newCycleBudget(lister any, now func() time.Time) *cycleBudget {
	b := &cycleBudget{lister: lister, now: now}
	if counter, ok := lister.(apiCallCounter); ok {
		b.counter, b.start = counter, counter.APICalls()
	}
	return b
}

func (b *cycleBudget) spent() int64 {
	if b.counter != nil {
		return b.counter.APICalls() - b.start
	}
	return b.fallback
}

// take reserves one list request under limit. A list request may follow
// several pages; the client page caps bound that overshoot.
func (b *cycleBudget) take(ctx context.Context, limit int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reconcileRateLimited(b.lister, b.now()) {
		return ErrReconcileRateLimited
	}
	if b.spent() >= limit {
		return errReconcileBudgetSpent
	}
	b.fallback++
	return nil
}

// reconcileRepositories returns the cached repository list, refreshing it
// every reconcileReposTTL. A listing cut at its page cap is used as is but
// only cached for reconcileTruncatedReposTTL.
func (h *githubWebhookHandler) reconcileRepositories(ctx context.Context, budget *cycleBudget, now time.Time) ([]string, error) {
	state := &h.reconcile
	allow := h.reconcileAllowlist()
	if len(allow) > 0 {
		if state.repos != nil && now.Sub(state.reposAt) < state.reposTTL {
			return state.repos, nil
		}
		repos := h.mergeReconcileRepos(allow)
		state.repos, state.reposAt, state.reposTTL = repos, now, reconcileReposTTL
		return repos, nil
	}
	if state.repos != nil && now.Sub(state.reposAt) < state.reposTTL {
		return state.repos, nil
	}
	if err := budget.take(ctx, reconcileCallBudget); err != nil {
		return nil, err
	}
	ttl := reconcileReposTTL
	repos, err := h.opts.WorkflowJobs.ListRepositories(ctx, h.service.cfg.GitHub.Scope)
	if err != nil {
		if !errors.Is(err, github.ErrPageCapReached) {
			return nil, err
		}
		h.metrics.pageCap.WithLabelValues("repositories").Inc()
		ttl = reconcileTruncatedReposTTL
		log.Printf("github reconcile WARNING: repository listing hit its page cap; repositories past it are not reconciled: %v", err)
	}
	if repos == nil {
		repos = []string{}
	}
	repos = h.mergeReconcileRepos(repos)
	state.repos, state.reposAt, state.reposTTL = repos, now, ttl
	return repos, nil
}

func normalizeReconcileRepo(name string) string {
	name = strings.TrimSpace(name)
	owner, repo, ok := strings.Cut(name, "/")
	if !ok {
		return ""
	}
	owner, repo = strings.TrimSpace(owner), strings.TrimSpace(repo)
	if owner == "" || repo == "" || strings.Contains(repo, "/") {
		return ""
	}
	return owner + "/" + repo
}

func reconcileRepoKey(name string) string {
	return strings.ToLower(normalizeReconcileRepo(name))
}

func (h *githubWebhookHandler) reconcileAllowlist() []string {
	if h == nil || h.service == nil {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, entry := range h.service.cfg.Broker.GitHubWebhook.ReconcileRepositories {
		name := normalizeReconcileRepo(entry)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	return out
}

func (h *githubWebhookHandler) priorityRepositories() []string {
	if h == nil || h.service == nil {
		return nil
	}
	scope := h.service.cfg.GitHub.Scope
	owner := strings.TrimSpace(scope.Owner)
	if owner == "" {
		owner = strings.TrimSpace(scope.Organization)
	}
	repo := strings.TrimSpace(scope.Repository)
	if owner == "" || repo == "" {
		return nil
	}
	return []string{owner + "/" + repo}
}

func (h *githubWebhookHandler) noteWebhookRepository(repository string) {
	name := normalizeReconcileRepo(repository)
	if name == "" || h.service == nil {
		return
	}
	h.seenReposMu.Lock()
	defer h.seenReposMu.Unlock()
	if h.seenRepos == nil {
		h.seenRepos = map[string]time.Time{}
	}
	h.seenRepos[strings.ToLower(name)] = h.service.now()
}

func (h *githubWebhookHandler) preferredRepositories() []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(name string) {
		name = normalizeReconcileRepo(name)
		key := strings.ToLower(name)
		if name == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	if h.service != nil {
		for _, pool := range h.service.cfg.Pools {
			for _, entry := range pool.WebhookRepositories {
				if strings.Contains(entry, "*") {
					continue
				}
				add(entry)
			}
		}
	}
	type seenRepo struct {
		name string
		at   time.Time
	}
	var recent []seenRepo
	h.seenReposMu.Lock()
	for key, at := range h.seenRepos {
		recent = append(recent, seenRepo{name: key, at: at})
	}
	h.seenReposMu.Unlock()
	sort.SliceStable(recent, func(i, j int) bool {
		return recent[i].at.After(recent[j].at)
	})
	for _, item := range recent {
		add(item.name)
	}
	return out
}

func (h *githubWebhookHandler) mergeReconcileRepos(repos []string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		name = normalizeReconcileRepo(name)
		key := strings.ToLower(name)
		if name == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	in := map[string]string{}
	var input []string
	for _, repo := range repos {
		name := normalizeReconcileRepo(repo)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, ok := in[key]; ok {
			continue
		}
		in[key] = name
		input = append(input, name)
	}
	for _, repo := range h.priorityRepositories() {
		add(repo)
	}
	for _, repo := range h.preferredRepositories() {
		if orig, ok := in[strings.ToLower(normalizeReconcileRepo(repo))]; ok {
			add(orig)
		}
	}
	for _, repo := range input {
		add(repo)
	}
	return out
}

func splitPriorityRepos(repos, priority []string) (pri, rest []string) {
	priKeys := map[string]struct{}{}
	for _, repo := range priority {
		key := reconcileRepoKey(repo)
		if key == "" {
			continue
		}
		priKeys[key] = struct{}{}
	}
	seen := map[string]struct{}{}
	for _, repo := range repos {
		name := normalizeReconcileRepo(repo)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if _, ok := priKeys[key]; ok {
			pri = append(pri, name)
			continue
		}
		rest = append(rest, name)
	}
	for _, repo := range priority {
		name := normalizeReconcileRepo(repo)
		key := strings.ToLower(name)
		if name == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		pri = append(pri, name)
	}
	return pri, rest
}

type runAdmitDecision struct {
	reason      string
	until       time.Time
	queuedSince time.Time
}

type reconcileRun struct {
	h            *githubWebhookHandler
	budget       *cycleBudget
	allocated    int
	firstErr     error
	partial      bool
	oldestQueued time.Time
}

// cutoff records a deadline cutoff for key and reports whether the unit hit
// reconcileRunMaxCutoffs in a row and should be skipped this pass.
func (r *reconcileRun) cutoff(unit, key string) bool {
	state := &r.h.reconcile
	if state.cutoffs == nil {
		state.cutoffs = map[string]int{}
	}
	state.cutoffs[key]++
	if state.cutoffs[key] < reconcileRunMaxCutoffs {
		return false
	}
	delete(state.cutoffs, key)
	r.h.metrics.skipped.WithLabelValues(unit).Inc()
	log.Printf("github reconcile WARNING: %s %s hit the scan deadline %d times in a row; skipping it this pass", unit, key, reconcileRunMaxCutoffs)
	return true
}

func (r *reconcileRun) keepErr(err error) {
	if r.firstErr == nil {
		r.firstErr = err
	}
}

// scan advances sc through repos until sc.remaining reaches zero or the call
// budget, rate limit or context stops it. A repository or run is marked done
// only after its work finished; when ctx ends mid-call the cursor stays put and
// the next cycle retries the same repository or run.
func (r *reconcileRun) scan(ctx context.Context, deferred *deferredWorkflowJob, duration time.Duration, sc *repoScanner, repos []string, since time.Time, window time.Duration, limit int64) error {
	h := r.h
	lister := h.opts.WorkflowJobs
	for sc.remaining > 0 || sc.repo != "" {
		if sc.repo == "" {
			idx := sc.cursor % len(repos)
			repository := strings.TrimSpace(repos[idx])
			if !h.service.AcceptsWebhookRepository(repository) {
				sc.cursor = idx + 1
				sc.remaining--
				continue
			}
			if err := r.budget.take(ctx, limit); err != nil {
				return err
			}
			runs, err := lister.ListQueuedWorkflowRuns(ctx, repository, since)
			repoKey := fmt.Sprintf("%s@%s", repository, window)
			if ctxErr := ctx.Err(); ctxErr != nil {
				if r.cutoff("repo", repoKey) {
					// Skip a listing that keeps hanging.
					sc.cursor = idx + 1
					sc.remaining--
				}
				return ctxErr // otherwise re-list this repository next cycle
			}
			delete(h.reconcile.cutoffs, repoKey)
			sc.cursor = idx + 1
			if err != nil {
				if !errors.Is(err, github.ErrPageCapReached) {
					r.partial = true
					r.keepErr(err)
					sc.remaining--
					continue
				}
				r.partial = true
				h.metrics.pageCap.WithLabelValues("runs").Inc()
				log.Printf("github reconcile WARNING: %s hit the queued-run page cap (%d pages); its oldest queued runs in the %s window were skipped this pass", repository, github.MaxQueuedRunPages, window)
			}
			sc.repo, sc.runs, sc.pos = repository, runs, 0
		}
		for sc.pos < len(sc.runs) {
			if err := r.budget.take(ctx, limit); err != nil {
				return err
			}
			runID := sc.runs[sc.pos]
			// Counted per scan window: the two scans interleave their
			// cutoffs of a shared run, and one scan skipping it must not
			// reset the other's count.
			key := fmt.Sprintf("%s#%d@%s", sc.repo, runID, window)
			if r.processRun(ctx, deferred, duration, sc.repo, runID) {
				return errReconcileAdmissionDeferred
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				if r.cutoff("run", key) {
					sc.pos++ // skip a run that keeps hanging
				}
				return ctxErr // otherwise retry this run next cycle; allocation is idempotent
			}
			delete(h.reconcile.cutoffs, key)
			sc.pos++
		}
		sc.repo, sc.runs, sc.pos = "", nil, 0
		sc.remaining--
	}
	return nil
}

// processRun reports deliberate admission deferral separately from an actual deadline.
func (r *reconcileRun) processRun(ctx context.Context, deferred *deferredWorkflowJob, duration time.Duration, repository string, runID int64) bool {
	h := r.h
	if decision, ok := h.cachedRunDecision(repository, runID); ok && decision.reason == "actor_not_allowed" {
		r.noteQueued(decision.queuedSince)
		return false
	}
	seenAt := h.service.now()
	jobs, err := h.opts.WorkflowJobs.ListWorkflowJobs(ctx, repository, runID)
	if ctx.Err() != nil {
		return false // the caller retries this run next cycle
	}
	if err != nil {
		if !errors.Is(err, github.ErrPageCapReached) {
			r.partial = true
			r.keepErr(err)
			return false
		}
		r.partial = true
		h.metrics.pageCap.WithLabelValues("jobs").Inc()
		log.Printf("github reconcile WARNING: %s run %d hit the job page cap (%d pages); its remaining jobs were skipped", repository, runID, github.MaxWorkflowJobPages)
	}
	// Record the entire returned page before a single admission can defer.
	for _, job := range jobs {
		h.observeWorkflowJob(repository, job, seenAt)
	}
	// Prefer jobs whose prior allocation already ended: shared labels like
	// shared pool labels let other queued jobs steal the runner, and those
	// stranded jobs must be re-served before fresh ones (uecb#201).
	sort.SliceStable(jobs, func(i, j int) bool {
		return r.terminalPriority(jobs[i].ID) > r.terminalPriority(jobs[j].ID)
	})
	var oldest time.Time
	for _, job := range jobs {
		if job.ID <= 0 || job.Status != "queued" {
			continue
		}
		if _, ok := h.service.MatchWebhookPoolForRepository(job.Labels, repository); !ok {
			continue
		}
		at := jobQueuedAt(job)
		r.noteQueued(at)
		if !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
		if job.RunID == 0 {
			job.RunID = runID
		}
		// Interleaved recent/deep scans may both discover this job. Once
		// deferred, only its owning scan should retry it next cycle.
		if job.ID == h.reconcile.deferredRecent.jobID || job.ID == h.reconcile.deferredDeep.jobID {
			continue
		}
		if _, supported := h.opts.WorkflowJobs.(workflowJobGetter); supported && reconcileAdmissionTooLate(ctx, duration) {
			// Do not spend the one continuation slot on a job already covered;
			// on-time candidates keep the ordinary allocation path unchanged.
			if live, found := h.service.findByWorkflowJobID(job.ID); found && !isTerminalAllocationState(live.State) {
				continue
			}
			*deferred = deferredWorkflowJob{repository: repository, jobID: job.ID}
			h.noteRunQueuedSince(repository, runID, oldest)
			return true
		}

		payload := workflowJobPayload{Action: "queued"}
		payload.WorkflowJob.ID = job.ID
		payload.WorkflowJob.RunID = job.RunID
		payload.WorkflowJob.Labels = job.Labels
		payload.Repository.FullName = repository
		result, _, err := h.process(github.WithJITMinimumTime(ctx, reconcileAdmissionFloor(duration)), payload)
		if _, supported := h.opts.WorkflowJobs.(workflowJobGetter); supported && errors.Is(err, github.ErrJITRegistrationDeferred) {
			*deferred = deferredWorkflowJob{repository: repository, jobID: job.ID}
			h.noteRunQueuedSince(repository, runID, oldest)
			return true
		}
		if err != nil {
			r.keepErr(fmt.Errorf("reconcile %s job %d: %w", repository, job.ID, err))
			continue
		}
		if result["status"] == "allocated" {
			r.allocated++
		}
	}
	h.noteRunQueuedSince(repository, runID, oldest)
	return false
}

var errReconcileAdmissionDeferred = errors.New("reconcile queued job admission deferred")

type deferredWorkflowJob struct {
	repository string
	jobID      int64
}

func reconcileAdmissionFloor(duration time.Duration) time.Duration {
	// Reserve at most one fifth of a scan (5s in production); short test
	// deadlines retain the same ratio. The parent deadline always wins.
	return min(5*time.Second, duration/5)
}

func reconcileAdmissionTooLate(ctx context.Context, duration time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < reconcileAdmissionFloor(duration)
}

// Resume at most one candidate per scan before any potentially slow list call.
// Re-fetch current queue status and labels; never allocate from a stale list.
func (r *reconcileRun) resumeDeferred(ctx context.Context, slot *deferredWorkflowJob, limit int64, duration time.Duration) error {
	if slot.jobID == 0 {
		return nil
	}
	if err := r.budget.take(ctx, limit); err != nil {
		return err
	}
	if reconcileAdmissionTooLate(ctx, duration) {
		return errReconcileAdmissionDeferred
	}
	candidate := *slot
	// A candidate gets one priority attempt. A failed or hung status read
	// must not permanently block the normal cursor; ordinary discovery
	// and the terminal-allocation rescue still cover it.
	*slot = deferredWorkflowJob{}
	getter := r.h.opts.WorkflowJobs.(workflowJobGetter)
	// Reserve part of the fresh scan for normal discovery if this candidate
	// itself hangs. The ordinary cursor can still make progress.
	ctx, cancel := context.WithTimeout(ctx, duration/2)
	defer cancel()
	seenAt := r.h.service.now()
	job, err := getter.GetWorkflowJob(ctx, candidate.repository, candidate.jobID)
	if err != nil {
		r.keepErr(fmt.Errorf("recheck deferred job %s#%d: %w", candidate.repository, candidate.jobID, err))
		return nil
	}
	if job.ID == candidate.jobID {
		r.h.observeWorkflowJob(candidate.repository, job, seenAt)
	}
	if job.ID != candidate.jobID || job.Status != "queued" || job.RunID <= 0 {
		return nil
	}
	if reconcileAdmissionTooLate(ctx, duration) {
		return nil
	}
	payload := workflowJobPayload{Action: "queued"}
	payload.WorkflowJob.ID, payload.WorkflowJob.RunID = job.ID, job.RunID
	payload.WorkflowJob.Labels = job.Labels
	payload.Repository.FullName = candidate.repository
	result, _, err := r.h.process(github.WithJITMinimumTime(ctx, reconcileAdmissionFloor(duration)), payload)
	if errors.Is(err, github.ErrJITRegistrationDeferred) {
		// This priority attempt did not send a POST either. Allow normal
		// discovery to advance rather than reinserting a monopolizing item.
		return nil
	}
	if err != nil {
		r.keepErr(fmt.Errorf("reconcile deferred job %s#%d: %w", candidate.repository, candidate.jobID, err))
	} else if result["status"] == "allocated" {
		r.allocated++
	}
	return nil
}

func (h *githubWebhookHandler) observeWorkflowJob(repo string, job github.WorkflowJob, seen time.Time) {
	switch job.Status {
	case "queued":
		if pool, ok := h.service.MatchWebhookPoolForRepository(job.Labels, repo); ok {
			h.metrics.queue.queued(job.ID, pool.Name, job.CreatedAt, seen)
		}
	case "in_progress", "completed":
		h.metrics.queue.assigned(job.ID, seen)
	}
}

func jobQueuedAt(job github.WorkflowJob) time.Time {
	if !job.CreatedAt.IsZero() {
		return job.CreatedAt
	}
	return job.StartedAt
}

func (r *reconcileRun) noteQueued(at time.Time) {
	if at.IsZero() {
		return
	}
	if r.oldestQueued.IsZero() || at.Before(r.oldestQueued) {
		r.oldestQueued = at
	}
}

// terminalPriority ranks jobs for reconcile: 1 when the store only has a
// terminal allocation for the job (needs re-serve), else 0.
func (r *reconcileRun) terminalPriority(jobID int64) int {
	existing, ok := r.h.service.findByWorkflowJobID(jobID)
	if ok && isTerminalAllocationState(existing.State) {
		return 1
	}
	return 0
}

// workflowJobGetter is optional on WorkflowJobs; when present the rescue pass
// verifies GitHub still shows the job as queued before reallocating.
type workflowJobGetter interface {
	GetWorkflowJob(context.Context, string, int64) (github.WorkflowJob, error)
}

// rescueTerminalQueuedJobs re-serves jobs whose allocation ended while GitHub
// still has them queued. This is preferred over per-job-only runner labels:
// workflows request shared labels (shared pool labels), so unique labels alone
// cannot stop GitHub assigning a runner to a different queued job.
func (r *reconcileRun) rescueTerminalQueuedJobs(ctx context.Context, callLimit int64) (int, error) {
	getter, ok := r.h.opts.WorkflowJobs.(workflowJobGetter)
	if !ok || getter == nil {
		return 0, nil
	}
	type candidate struct {
		jobID   int64
		repo    string
		labels  []string
		created time.Time
	}
	seen := map[int64]struct{}{}
	var candidates []candidate
	for _, status := range r.h.service.store.List() {
		if status.Request == nil || status.Request.WorkflowJobID <= 0 {
			continue
		}
		if !isTerminalAllocationState(status.State) {
			continue
		}
		jobID := status.Request.WorkflowJobID
		if _, dup := seen[jobID]; dup {
			continue
		}
		// A late registration already has a bounded priority recheck in
		// its own scan; do not retry it first in the terminal rescue lane.
		if jobID == r.h.reconcile.deferredRecent.jobID || jobID == r.h.reconcile.deferredDeep.jobID {
			continue
		}
		// Skip when a non-terminal allocation already covers the job.
		if live, found := r.h.service.findByWorkflowJobID(jobID); found && !isTerminalAllocationState(live.State) {
			continue
		}
		repo := strings.TrimSpace(status.Request.TargetRepository)
		if repo == "" {
			repo = strings.TrimSpace(status.Repository)
		}
		if repo == "" {
			continue
		}
		seen[jobID] = struct{}{}
		candidates = append(candidates, candidate{
			jobID:   jobID,
			repo:    repo,
			labels:  append([]string(nil), status.Request.Labels...),
			created: status.CreatedAt,
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].created.Before(candidates[j].created)
	})
	rescued := 0
	limit := callLimit
	if limit <= 0 {
		limit = 10
	}
	for _, c := range candidates {
		if err := r.budget.take(ctx, limit); err != nil {
			return rescued, err
		}
		seenAt := r.h.service.now()
		job, err := getter.GetWorkflowJob(ctx, c.repo, c.jobID)
		if err != nil {
			r.keepErr(fmt.Errorf("rescue get job %s#%d: %w", c.repo, c.jobID, err))
			continue
		}
		if job.ID == c.jobID {
			r.h.observeWorkflowJob(c.repo, job, seenAt)
		}
		if job.Status != "queued" {
			continue
		}
		labels := job.Labels
		if len(labels) == 0 {
			labels = c.labels
		}
		if _, ok := r.h.service.MatchWebhookPoolForRepository(labels, c.repo); !ok {
			continue
		}
		payload := workflowJobPayload{Action: "queued"}
		payload.WorkflowJob.ID = c.jobID
		payload.WorkflowJob.RunID = job.RunID
		payload.WorkflowJob.Labels = labels
		payload.Repository.FullName = c.repo
		result, _, err := r.h.process(ctx, payload)
		if err != nil {
			r.keepErr(fmt.Errorf("rescue %s job %d: %w", c.repo, c.jobID, err))
			continue
		}
		if result["status"] == "allocated" {
			rescued++
			r.allocated++
		}
	}
	return rescued, nil
}

// process handles an authenticated, leader-owned queued/completed delivery.
func (h *githubWebhookHandler) process(ctx context.Context, payload workflowJobPayload) (map[string]string, int, error) {
	jobID := payload.WorkflowJob.ID
	ignored := func(reason string) (map[string]string, int, error) {
		h.metrics.ignored.WithLabelValues(reason).Inc()
		return map[string]string{"status": "ignored", "reason": reason}, http.StatusOK, nil
	}
	repository := strings.TrimSpace(payload.Repository.FullName)
	if !h.service.AcceptsWebhookRepository(repository) {
		return ignored("foreign_repository")
	}
	h.noteWebhookRepository(repository)
	runner := WorkflowJobRunner{Repository: repository, Name: payload.WorkflowJob.RunnerName, ID: payload.WorkflowJob.RunnerID, StartedAt: payload.WorkflowJob.StartedAt}
	switch payload.Action {
	case "queued":
		pool, ok := h.service.MatchWebhookPoolForRepository(payload.WorkflowJob.Labels, repository)
		if !ok {
			if counted, err := h.service.HoldHostedWorkflowJob(repository, jobID, payload.WorkflowJob.Labels); err != nil {
				return nil, 0, err
			} else if counted {
				h.metrics.matched.WithLabelValues("github-hosted", "queued").Inc()
				return map[string]string{"status": "hosted_counted"}, http.StatusOK, nil
			}
			if h.service.scaleSetCovers(payload.WorkflowJob.Labels, repository) {
				return ignored("scale_set_listener")
			}
			if _, labelsMatch := h.service.MatchWebhookPool(payload.WorkflowJob.Labels); labelsMatch {
				return ignored("repository_not_allowed")
			}
			return ignored("no_matching_pool")
		}
		if !payload.WorkflowJob.CreatedAt.IsZero() {
			h.metrics.queue.queued(jobID, pool.Name, payload.WorkflowJob.CreatedAt, h.service.now())
		}
		var reason string
		var err error
		if pool.WebhookWorkflowTrust != nil {
			// A fresh check is required even if another job on this run was
			// admitted earlier or a prior delivery recorded an allocation.
			reason, err = h.checkTrustedWorkflowJob(ctx, pool, repository, payload)
		} else {
			reason, err = h.checkWorkflowRun(ctx, repository, jobID, payload.WorkflowJob.RunID)
		}
		if err != nil {
			return nil, 0, err
		}
		if reason != "" {
			return ignored(reason)
		}
		if pool.WebhookWorkflowTrust != nil {
			ctx = withTrustedWorkflowJob(ctx, pool.Name, jobID, repository)
		}
		allocation, created, err := h.service.AllocateForWorkflowJob(ctx, pool, jobID, repository, payload.WorkflowJob.Labels)
		if err != nil {
			if pool.WebhookWorkflowTrust != nil && workflowCapacityError(model.AllocationRequest{WorkflowJobID: jobID}, err) {
				// Re-discover and re-authorize via the GitHub reconciler; do
				// not persist an assertion that outlives this metadata read.
				return ignored("trusted_workflow_waiting_for_capacity")
			}
			if errors.Is(err, model.ErrUnknownSizeClass) {
				// A bad size label cannot be fixed by retrying the delivery.
				// Ack it and record the message; GitHub does not retry HTTP 500,
				// and a 500 would look like a broker outage.
				log.Printf("github webhook job=%d rejected: %v", jobID, err)
				h.metrics.ignored.WithLabelValues("unknown_size_class").Inc()
				return map[string]string{"status": "ignored", "reason": "unknown_size_class", "error": err.Error()}, http.StatusOK, nil
			}
			return nil, 0, err
		}
		if !created {
			return ignored("duplicate_job")
		}
		h.metrics.matched.WithLabelValues(string(pool.Name), "queued").Inc()
		return map[string]string{"status": "allocated", "allocation_id": allocation.ID, "pool": string(pool.Name)}, http.StatusAccepted, nil
	case "in_progress":
		h.metrics.queue.assigned(jobID, h.service.now())
		allocation, found, err := h.service.ClaimWorkflowJob(ctx, jobID, payload.WorkflowJob.RunnerName, payload.WorkflowJob.Labels, runner)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			return ignored("unknown_job")
		}
		h.metrics.matched.WithLabelValues(string(allocation.Pool), "in_progress").Inc()
		return map[string]string{"status": "claimed", "allocation_id": allocation.ID, "pool": string(allocation.Pool)}, http.StatusOK, nil
	default: // completed
		h.metrics.queue.assigned(jobID, h.service.now())
		if released, err := h.service.ReleaseHostedWorkflowJob(repository, jobID); err != nil {
			return nil, 0, err
		} else if released {
			h.metrics.matched.WithLabelValues("github-hosted", "completed").Inc()
			return map[string]string{"status": "hosted_released"}, http.StatusOK, nil
		}
		allocation, found, err := h.service.FinalizeWorkflowJob(ctx, jobID, payload.WorkflowJob.Conclusion, runner)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			return ignored("unknown_job")
		}
		h.metrics.matched.WithLabelValues(string(allocation.Pool), "completed").Inc()
		return map[string]string{"status": "finalized", "allocation_id": allocation.ID, "state": string(allocation.State)}, http.StatusOK, nil
	}
}

// checkWorkflowRun applies the fork and actor policies to a newly queued job.
// It returns an ignore reason, or an error when the run cannot be read.
func (h *githubWebhookHandler) checkWorkflowRun(ctx context.Context, repository string, jobID, runID int64) (string, error) {
	if !h.opts.RejectForks && len(h.opts.AllowedActors) == 0 {
		return "", nil
	}
	if _, exists := h.service.findByWorkflowJobID(jobID); exists {
		return "", nil
	}
	if decision, ok := h.cachedRunDecision(repository, runID); ok {
		return decision.reason, nil
	}
	if h.opts.WorkflowRun == nil {
		return "", errors.New("workflow run lookup is not configured")
	}
	run, err := h.opts.WorkflowRun(ctx, repository, runID)
	if err != nil {
		return "", fmt.Errorf("check workflow run %d of %s: %w", runID, repository, err)
	}
	reason := ""
	if h.opts.RejectForks && !strings.EqualFold(strings.TrimSpace(run.HeadRepository), repository) {
		reason = "fork_pull_request"
	} else if len(h.opts.AllowedActors) > 0 && (!matchActor(run.Actor, h.opts.AllowedActors) || !matchActor(run.TriggeringActor, h.opts.AllowedActors)) {
		reason = "actor_not_allowed"
	}
	h.rememberRunDecision(repository, runID, reason)
	return reason, nil
}

func runAdmitKey(repository string, runID int64) string {
	return fmt.Sprintf("%s#%d", repository, runID)
}

func (h *githubWebhookHandler) cachedRunDecision(repository string, runID int64) (runAdmitDecision, bool) {
	if h == nil || runID <= 0 {
		return runAdmitDecision{}, false
	}
	h.admitMu.Lock()
	defer h.admitMu.Unlock()
	decision, ok := h.admitCache[runAdmitKey(repository, runID)]
	if !ok || !h.service.now().Before(decision.until) {
		return runAdmitDecision{}, false
	}
	return decision, true
}

func (h *githubWebhookHandler) rememberRunDecision(repository string, runID int64, reason string) {
	if h == nil || runID <= 0 {
		return
	}
	ttl := runAdmitCacheTTL
	if reason == "actor_not_allowed" {
		ttl = actorNotAllowedCacheTTL
	} else if reason != "" {
		return
	}
	h.admitMu.Lock()
	defer h.admitMu.Unlock()
	if h.admitCache == nil {
		h.admitCache = map[string]runAdmitDecision{}
	}
	now := h.service.now()
	key := runAdmitKey(repository, runID)
	prev, exists := h.admitCache[key]
	if !exists && len(h.admitCache) >= max(h.admitSweepAt, admitCacheSweepFloor) {
		h.sweepAdmitCacheLocked(now)
	}
	h.admitCache[key] = runAdmitDecision{reason: reason, until: now.Add(ttl), queuedSince: prev.queuedSince}
}

// sweepAdmitCacheLocked drops expired run decisions. Without it the cache
// kept one entry per workflow run ever checked for the life of the pod
// (uecb#327). An expired decision is rebuilt by the next checkWorkflowRun, and
// processRun re-records queuedSince after process recreates the entry.
// Caller must hold h.admitMu.
func (h *githubWebhookHandler) sweepAdmitCacheLocked(now time.Time) {
	for key, decision := range h.admitCache {
		if !now.Before(decision.until) {
			delete(h.admitCache, key)
		}
	}
	h.admitSweepAt = max(2*len(h.admitCache), admitCacheSweepFloor)
}

func (h *githubWebhookHandler) noteRunQueuedSince(repository string, runID int64, since time.Time) {
	if h == nil || since.IsZero() || runID <= 0 {
		return
	}
	h.admitMu.Lock()
	defer h.admitMu.Unlock()
	if h.admitCache == nil {
		return
	}
	key := runAdmitKey(repository, runID)
	decision, ok := h.admitCache[key]
	if !ok {
		return
	}
	if decision.queuedSince.IsZero() || since.Before(decision.queuedSince) {
		decision.queuedSince = since
		h.admitCache[key] = decision
	}
}

func (h *githubWebhookHandler) observeOldestQueued(at time.Time) {
	if h == nil || h.metrics == nil || h.metrics.oldestQueued == nil {
		return
	}
	age := 0.0
	if !at.IsZero() && h.service != nil {
		age = h.service.now().Sub(at).Seconds()
		if age < 0 {
			age = 0
		}
	}
	h.metrics.oldestQueued.Set(age)
}

func (h *githubWebhookHandler) ignore(s *Server, w http.ResponseWriter, reason string) {
	h.metrics.ignored.WithLabelValues(reason).Inc()
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "reason": reason})
}

// metricEventName bounds label cardinality for attacker-chosen event headers.
func metricEventName(event string) string {
	switch event {
	case "workflow_job", "ping", "workflow_run", "push", "pull_request", "check_run", "check_suite":
		return event
	case "":
		return "none"
	default:
		return "other"
	}
}

func validGitHubSignature(secret string, body []byte, header string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// GitHubWebhookSecretFunc builds a Secret resolver from inline config or a
// Kubernetes secret reference.
func GitHubWebhookSecretFunc(cfg model.GitHubWebhookConfig, read func(ctx context.Context, name string) (map[string]string, error)) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if secret := strings.TrimSpace(cfg.Secret); secret != "" {
			return secret, nil
		}
		ref := strings.TrimSpace(cfg.SecretRef)
		if ref == "" || read == nil {
			return "", errors.New("githubWebhook secret is not configured")
		}
		data, err := read(ctx, ref)
		if err != nil {
			return "", err
		}
		key := strings.TrimSpace(cfg.SecretKey)
		if key == "" {
			key = "webhook_secret"
		}
		value := strings.TrimSpace(data[key])
		if value == "" {
			return "", errors.New("githubWebhook secret key " + key + " is empty")
		}
		return value, nil
	}
}
