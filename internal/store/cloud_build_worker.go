package store

import (
	"context"
	"regexp"
	"time"
)

var (
	cloudBuildScopedBuild   = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/(global|[a-z][a-z0-9-]{2,30}[a-z0-9])/builds/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	cloudBuildWorkerSubject = regexp.MustCompile(`^[0-9]{1,40}$`)
)

// CloudBuildWorkerClaim must be provided only by a trusted, independently
// verifying gate. This storage primitive checks an exact prior create claim
// and consumes the attempt atomically across replicas.
type CloudBuildWorkerClaim struct {
	Hold                     CloudBuildHold
	BuildName, WorkerSubject string
	Expires                  time.Time
}

func (s *CloudBuildBudget) ClaimCloudBuildWorker(ctx context.Context, c CloudBuildWorkerClaim) error {
	if !c.Hold.valid() || !cloudBuildScopedBuild.MatchString(c.BuildName) ||
		!cloudBuildWorkerSubject.MatchString(c.WorkerSubject) || c.Expires.IsZero() {
		return ErrCloudBuildClosed
	}
	h := c.Hold
	// The attempt, provider build, and unique worker principal can each be
	// consumed at most once. No read-then-insert race or in-memory fallback.
	result, err := s.db.ExecContext(ctx, `INSERT INTO uecb_cloud_build_worker_claims(attempt_id,build_name,worker_subject)
SELECT attempt_id,$7,$8 FROM uecb_cloud_build_holds
WHERE attempt_id=$1 AND account=$2 AND window_id=$3 AND request_sha=$4 AND billable=$5
AND queue=$6 AND phase='submitting' AND $9 > clock_timestamp()
AND $9 <= clock_timestamp() + interval '30 seconds' ON CONFLICT DO NOTHING`,
		h.Attempt, h.Account, h.WindowID, h.RequestSHA[:], h.BillableSeconds, h.QueueSeconds,
		c.BuildName, c.WorkerSubject, c.Expires.UTC())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrCloudBuildClaimed
	}
	return nil
}
