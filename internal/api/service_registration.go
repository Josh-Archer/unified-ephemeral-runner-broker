package api

import (
	"context"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const minimumRegistrationFailureAge = time.Minute

func (s *Service) registrationDeadlineElapsed(status model.AllocationStatus, now time.Time, staticLabel bool) bool {
	// Pending, reserved, and warm allocations have no active registration lease.
	// Legacy ready records have no reliable launch time and keep their job lease.
	return status.State == model.StateReady && status.ReadyAt != nil && !status.ReadyAt.IsZero() &&
		!status.IsClaimed() && (staticLabel || !status.IsRegistered()) &&
		!status.ReadyAt.Add(s.effectiveRegistrationTimeout(status)).After(now)
}

func (s *Service) expireRegistration(status model.AllocationStatus, now time.Time, staticLabel bool, message string) (model.AllocationStatus, bool) {
	if !s.registrationDeadlineElapsed(status, now, staticLabel) {
		return model.AllocationStatus{}, false
	}
	// Recheck under the store's lock. A register or claim can arrive after
	// the sweep lists allocations, including through another replica.
	expired, saved, err := s.store.UpdateAllocation(status.ID, func(current *model.AllocationStatus) bool {
		if current.Pool != status.Pool || current.SelectedBackend != status.SelectedBackend ||
			!s.registrationDeadlineElapsed(*current, now, staticLabel) {
			return false
		}
		current.State = model.StateExpired
		current.ExpiresAt = now
		current.Error = message
		return true
	})
	if err != nil {
		logAllocationEvent(context.Background(), "allocation_expiry_save_failed", map[string]string{
			"allocation_id": allocationIDLabel(status.ID),
			"error":         err.Error(),
		})
	}
	if saved {
		s.notifyLifecycleTerminal(expired)
	}
	return expired, saved
}

func (s *Service) sweepRegistrationExpiry(status model.AllocationStatus, now time.Time) bool {
	staticLabel := s.isStaticLabelBackend(status.Pool, status.SelectedBackend)
	reason := "unregistered"
	message := "allocation expired: runner never registered or claimed within registration timeout"
	if staticLabel {
		reason = "unclaimed"
		message = "allocation expired: static runner label never claimed within registration timeout"
	}
	expired, ok := s.expireRegistration(status, now, staticLabel, message)
	if !ok {
		return false
	}

	ctx := context.Background()
	countFailure := now.Sub(*expired.ReadyAt) >= minimumRegistrationFailureAge
	if pool, err := s.resolvePool(expired.Pool); err == nil {
		s.releaseStaleLabel(ctx, pool, expired.SelectedBackend, expired)
		if countFailure {
			s.recordBackendFailureClass(pool, expired.SelectedBackend, backend.FailureReasonWaitTimeout, now)
		}
	} else {
		s.reclaimStaleRunnerLabel(ctx, expired)
	}
	if countFailure {
		s.recordRegistrationExpiry(expired.Pool, expired.SelectedBackend, now)
	}
	s.observer.ObserveAllocationExpired(expired.Pool, expired.SelectedBackend, reason)
	logAllocationEvent(ctx, "allocation_expired", map[string]string{
		"allocation_id":   allocationIDLabel(expired.ID),
		"pool":            string(expired.Pool),
		"backend":         string(expired.SelectedBackend),
		"runner_label":    expired.RunnerLabel,
		"reason":          reason,
		"runner_evidence": expiryRunnerEvidence(expired, staticLabel),
	})
	return true
}
