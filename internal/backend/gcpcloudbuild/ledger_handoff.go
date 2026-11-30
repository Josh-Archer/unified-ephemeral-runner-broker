package gcpcloudbuild

import (
	"context"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

type createLedger interface {
	Reserve(context.Context, store.CloudBuildHold) error
	Claim(context.Context, store.CloudBuildHold) (time.Time, error)
}

var _ createLedger = (*store.CloudBuildBudget)(nil)

// bindCreateLedger belongs to a future trusted controller; a caller cannot
// supply the window. No window opening, pool activation or billing check is
// performed here. Reserve is idempotent; Claim is a one-shot durable CAS.
func bindCreateLedger(ledger createLedger, window store.CloudBuildWindow) claimCreate {
	return func(ctx context.Context, attempt string, hold Hold, digest [32]byte) (time.Time, error) {
		if ledger == nil || window.ID == "" || window.Account != hold.BillingAccount ||
			!window.Opens.Equal(hold.WindowStartsAt) || !window.Closes.Equal(hold.WindowEndsAt) ||
			!window.Checked.Equal(hold.CheckedAt) || window.AllowanceSeconds != hold.OpeningAllowanceSeconds {
			return time.Time{}, ErrUnverified
		}
		row := store.CloudBuildHold{Attempt: attempt, Account: hold.BillingAccount, WindowID: window.ID,
			RequestSHA: digest, BillableSeconds: hold.BillableSeconds, QueueSeconds: hold.QueueSeconds}
		if err := ledger.Reserve(ctx, row); err != nil {
			return time.Time{}, errUncertain
		}
		return ledger.Claim(ctx, row)
	}
}
