package gcpcloudbuild

import (
	"context"
	"errors"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

// pilotAdapter connects the reviewed fixed-image lifecycle to an accounting
// window and its durable create claim. It intentionally does not implement
// backend.Backend: a positive build receipt is not an authenticated runner.
type pilotAdapter struct {
	client *lifecycle
	ledger createLedger
	now    func() time.Time
}

func newPilotAdapter(client *lifecycle, ledger createLedger, now func() time.Time) (*pilotAdapter, error) {
	if client == nil || ledger == nil || now == nil {
		return nil, ErrUnverified
	}
	return &pilotAdapter{client: client, ledger: ledger, now: now}, nil
}

// startFixed performs at most one claimed create for the attempt. A lost
// acknowledgement can only go through observe; do not call startFixed for a
// replacement job. The trusted controller supplies the accounting envelope,
// never a workflow, and retains the attempt ID across restarts.
func (a *pilotAdapter) startFixed(ctx context.Context, attempt string, shape Shape, proof AccountProof, window store.CloudBuildWindow) (buildRef, error) {
	if window.ID == "" || window.Account != proof.BillingAccount ||
		!window.Opens.Equal(proof.WindowStartsAt) || !window.Closes.Equal(proof.WindowEndsAt) ||
		!window.Checked.Equal(proof.CheckedAt) || window.AllowanceSeconds != proof.OpeningAllowanceSeconds ||
		!a.now().Before(window.ProofExpiry) {
		return buildRef{}, ErrUnverified
	}
	// Verify provider-side payer binding before any durable claim or create.
	if err := a.client.verifyBillingBinding(ctx, proof.BillingAccount); err != nil {
		return buildRef{}, ErrUnverified
	}
	// Payer readback can take time; do not start with a window that expired
	// while waiting. submit also rechecks the shared accounting proof.
	if !a.now().Before(window.ProofExpiry) {
		return buildRef{}, ErrUnverified
	}
	ref, err := a.client.submit(ctx, attempt, shape, proof, a.now, bindCreateLedger(a.ledger, window))
	if err == nil {
		return ref, nil
	}
	if errors.Is(err, ErrUnverified) {
		return buildRef{}, ErrUnverified
	}
	// Do not let a scheduler interpret any post-attempt error as a safe
	// fallback. The hold remains charged at its maximum.
	return buildRef{}, errUncertain
}

// observe is read-only. With no acknowledged ID it looks for a unique
// provider build with the exact attempt tag, then verifies it via GET. It
// cannot create, cancel, register a runner, settle, or reopen the hold.
func (a *pilotAdapter) observe(ctx context.Context, attempt, id string) (buildRef, error) {
	if id == "" {
		ref, err := a.client.find(ctx, attempt)
		if err != nil {
			return buildRef{}, err
		}
		id = ref.ID
	}
	return a.client.status(ctx, id, attempt)
}
