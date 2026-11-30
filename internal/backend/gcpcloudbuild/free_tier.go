// Package gcpcloudbuild contains offline policy for a future Cloud Build
// adapter. It does not register a backend or send Cloud Build requests.
package gcpcloudbuild

import (
	"errors"
	"regexp"
	"time"
)

const (
	MonthlyCeilingSeconds = 2500 * 60
	maxExecution          = 10 * time.Minute
	maxQueue              = 5 * time.Minute
	maxProofAge           = 5 * time.Minute
)

var (
	ErrUnverified = errors.New("cloud build free-tier proof or shape not verified")
	accountID     = regexp.MustCompile(`^billingAccounts/[A-F0-9]{6}-[A-F0-9]{6}-[A-F0-9]{6}$`)
)

type Shape struct {
	MachineType                string
	WorkerPool                 string // Empty is the Google default pool, not a private pool.
	DiskGiB                    int
	ExecutionTimeout, QueueTTL time.Duration
	// Must be a conservative independently established upper bound for
	// billable startup/teardown outside the execution timeout.
	BilledPadding                               time.Duration
	DefaultPoolPinned, NoAncillaryChargesProven bool
}

type AccountProof struct {
	BillingAccount                          string
	WindowStartsAt, WindowEndsAt, CheckedAt time.Time
	// A reviewed account-level opening allowance, net of prior usage and
	// external holds. Subsequent deductions occur only in the shared ledger.
	OpeningAllowanceSeconds         int
	ExclusiveLaunchAndBudgetControl bool
}

type Hold struct {
	BillingAccount                                         string
	WindowStartsAt, WindowEndsAt, CheckedAt                time.Time
	OpeningAllowanceSeconds, BillableSeconds, QueueSeconds int
}

// PlanHold is a pure precondition, not evidence attestation or accounting.
// An operator-controlled source must verify actual account attribution,
// eligibility, exclusive launch control and ancillary costs. Before any send,
// a future adapter must atomically store this full hold and an idempotency key
// in one durable account-wide ledger, and never release on an ambiguous send.
func PlanHold(shape Shape, proof AccountProof, now time.Time) (Hold, error) {
	if shape.MachineType != "E2_STANDARD_2" || shape.WorkerPool != "" ||
		!shape.DefaultPoolPinned || !shape.NoAncillaryChargesProven ||
		shape.DiskGiB < 1 || shape.DiskGiB > 100 ||
		shape.QueueTTL < time.Second || shape.QueueTTL > maxQueue ||
		shape.ExecutionTimeout < time.Second || shape.ExecutionTimeout > maxExecution ||
		shape.BilledPadding < time.Minute || shape.BilledPadding > maxExecution ||
		!proof.ExclusiveLaunchAndBudgetControl || !accountID.MatchString(proof.BillingAccount) ||
		proof.OpeningAllowanceSeconds < 1 || proof.OpeningAllowanceSeconds > MonthlyCeilingSeconds ||
		proof.WindowStartsAt.IsZero() || !now.Before(proof.WindowEndsAt) ||
		proof.WindowEndsAt.Sub(proof.WindowStartsAt) < 27*24*time.Hour ||
		proof.WindowEndsAt.Sub(proof.WindowStartsAt) > 32*24*time.Hour ||
		proof.CheckedAt.Before(proof.WindowStartsAt) || now.Before(proof.CheckedAt) ||
		now.Sub(proof.CheckedAt) > maxProofAge {
		return Hold{}, ErrUnverified
	}
	execution := shape.ExecutionTimeout + shape.BilledPadding
	// Queue time is not billed, but acceptance plus queueing can cross the
	// billing window. Do not reserve in one window for use in another.
	if !now.Add(shape.QueueTTL + execution).Before(proof.WindowEndsAt) {
		return Hold{}, ErrUnverified
	}
	seconds := int((execution + time.Second - 1) / time.Second)
	if seconds > proof.OpeningAllowanceSeconds {
		return Hold{}, ErrUnverified
	}
	return Hold{proof.BillingAccount, proof.WindowStartsAt, proof.WindowEndsAt, proof.CheckedAt,
		proof.OpeningAllowanceSeconds, seconds, int((shape.QueueTTL + time.Second - 1) / time.Second)}, nil
}
