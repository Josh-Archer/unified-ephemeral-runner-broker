package api

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	observedQueueLimit         = 4096
	observedQueueFresh         = 5 * time.Minute
	observedQueueTTL           = 24 * time.Hour
	observedQueuePruneInterval = time.Minute
)

var (
	observedCount        = prometheus.NewDesc("uecb_github_queue_observed_jobs", "Matched workflow jobs last observed queued; not a total GitHub queue size.", []string{"pool"}, nil)
	observedCreated      = prometheus.NewDesc("uecb_github_queue_oldest_observed_created_timestamp_seconds", "GitHub creation time of the oldest tracked queued job with a known timestamp.", []string{"pool"}, nil)
	observedSeen         = prometheus.NewDesc("uecb_github_queue_oldest_observed_last_seen_timestamp_seconds", "Most recent confirmation of that same oldest queued job.", []string{"pool"}, nil)
	observedComplete     = prometheus.NewDesc("uecb_github_queue_recent_scan_complete", "Whether the last attempted recent-window reconcile fully covered its repository scope.", nil, nil)
	observedLastComplete = prometheus.NewDesc("uecb_github_queue_recent_scan_last_complete_timestamp_seconds", "Time of the last complete recent-window observation; not all-age coverage.", nil, nil)
	observedSaturated    = prometheus.NewDesc("uecb_github_queue_observation_saturated", "Whether the observer has dropped a new queued observation and the tracker remains full.", nil, nil)
	observedFreshCreated = prometheus.NewDesc("uecb_github_queue_oldest_fresh_created_timestamp_seconds", "GitHub creation time of the oldest tracked queued job confirmed within five minutes.", []string{"pool"}, nil)
	observedFreshSeen    = prometheus.NewDesc("uecb_github_queue_oldest_fresh_last_seen_timestamp_seconds", "Last confirmation of that same fresh oldest job.", []string{"pool"}, nil)
	observedStaleCount   = prometheus.NewDesc("uecb_github_queue_stale_observed_jobs", "Tracked jobs not confirmed queued within five minutes; current status unknown.", []string{"pool"}, nil)
	observedExpired      = prometheus.NewDesc("uecb_github_queue_observations_expired_total", "Stale queued observations pruned after 24 hours without assignment evidence; not recoveries.", nil, nil)
)

type queuedObservation struct {
	pool          model.PoolName
	created, seen time.Time
	assigned      bool
}

type observedQueue struct {
	mu                  sync.Mutex
	jobs                map[int64]queuedObservation
	pools               map[model.PoolName]struct{}
	complete, saturated bool
	assignedCount       int
	lastComplete        time.Time
	lastPruned          time.Time
	now                 func() time.Time
	expired             uint64
}

func (q *observedQueue) clock() time.Time {
	if q.now != nil {
		return q.now()
	}
	return time.Now()
}

func (q *observedQueue) pruneLocked(now time.Time) {
	if !q.lastPruned.IsZero() && now.Sub(q.lastPruned) < observedQueuePruneInterval {
		return
	}
	q.lastPruned = now
	for id, job := range q.jobs {
		if now.Sub(job.seen) < observedQueueTTL {
			continue
		}
		delete(q.jobs, id)
		if job.assigned {
			q.assignedCount--
		} else {
			q.expired++
		}
	}
	if len(q.jobs) < observedQueueLimit {
		q.saturated = false
	}
}

func (q *observedQueue) queued(id int64, pool model.PoolName, created, seen time.Time) {
	if id <= 0 || pool == "" || seen.IsZero() {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.clock()
	q.pruneLocked(now)
	if now.Sub(seen) >= observedQueueTTL {
		return
	}
	if q.jobs == nil {
		q.jobs = make(map[int64]queuedObservation)
		q.pools = make(map[model.PoolName]struct{})
	}
	job, exists := q.jobs[id]
	if job.assigned || (exists && seen.Before(job.seen)) {
		return
	}
	if !exists && len(q.jobs) >= observedQueueLimit {
		if q.assignedCount == 0 {
			q.saturated = true
			return
		}
		// Reclaim the oldest settled tombstone first. Never erase known
		// queued work to make space for new work during a partial scan.
		var oldestID int64
		var oldest time.Time
		for otherID, other := range q.jobs {
			if other.assigned && (oldestID == 0 || other.seen.Before(oldest)) {
				oldestID, oldest = otherID, other.seen
			}
		}
		if oldestID == 0 {
			q.saturated = true
			return
		}
		delete(q.jobs, oldestID)
		q.assignedCount--
	}
	if created.IsZero() || created.After(seen) {
		created = job.created
	}
	q.jobs[id] = queuedObservation{pool: pool, created: created, seen: seen}
	q.pools[pool] = struct{}{}
}

func (q *observedQueue) assigned(id int64, seen time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if id <= 0 || seen.IsZero() {
		return
	}
	job, ok := q.jobs[id]
	if seen.Before(job.seen) || (!ok && len(q.jobs) >= observedQueueLimit) {
		return
	}
	if q.jobs == nil {
		q.jobs = make(map[int64]queuedObservation)
		q.pools = make(map[model.PoolName]struct{})
	}
	if !job.assigned {
		q.assignedCount++
	}

	job.assigned = true
	job.seen = seen
	q.jobs[id] = job
}

func (q *observedQueue) scan(complete bool, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.complete = complete
	if complete {
		q.lastComplete = now
	}
}

func (q *observedQueue) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{observedCount, observedCreated, observedSeen, observedComplete, observedLastComplete, observedSaturated, observedFreshCreated, observedFreshSeen, observedStaleCount, observedExpired} {
		ch <- d
	}
}

func (q *observedQueue) Collect(ch chan<- prometheus.Metric) {
	type summary struct {
		count, stale  int
		oldest, fresh queuedObservation
	}
	q.mu.Lock()
	now := q.clock()
	q.pruneLocked(now)
	pools := make(map[model.PoolName]summary, len(q.pools))
	for pool := range q.pools {
		pools[pool] = summary{}
	}
	for _, job := range q.jobs {
		if job.assigned {
			continue
		}
		sample := pools[job.pool]
		sample.count++
		if olderQueueObservation(job, sample.oldest) {
			sample.oldest = job
		}
		if age := now.Sub(job.seen); age < 0 || age > observedQueueFresh {
			sample.stale++
		} else if olderQueueObservation(job, sample.fresh) {
			sample.fresh = job
		}
		pools[job.pool] = sample
	}
	complete, saturated, completed, expired := q.complete, q.saturated, q.lastComplete, q.expired
	q.mu.Unlock()
	emit := func(d *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	for pool, sample := range pools {
		emit(observedCount, float64(sample.count), string(pool))
		emit(observedCreated, queueUnix(sample.oldest.created), string(pool))
		emit(observedSeen, queueUnix(sample.oldest.seen), string(pool))
		emit(observedFreshCreated, queueUnix(sample.fresh.created), string(pool))
		emit(observedFreshSeen, queueUnix(sample.fresh.seen), string(pool))
		emit(observedStaleCount, float64(sample.stale), string(pool))
	}
	emit(observedComplete, queueBool(complete))
	emit(observedLastComplete, queueUnix(completed))
	emit(observedSaturated, queueBool(saturated))
	ch <- prometheus.MustNewConstMetric(observedExpired, prometheus.CounterValue, float64(expired))
}

func olderQueueObservation(job, prior queuedObservation) bool {
	return !job.created.IsZero() && (prior.created.IsZero() || job.created.Before(prior.created) ||
		(job.created.Equal(prior.created) && job.seen.Before(prior.seen)))
}

func queueUnix(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.Unix())
}

func queueBool(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
