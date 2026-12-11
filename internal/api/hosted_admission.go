package api

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

// hostedHoldTTL bounds how long a lost completed event can keep a hosted job
// counted. GitHub stops a hosted job after six hours.
const hostedHoldTTL = 7 * time.Hour

// hostedOverflowPool returns the pool whose hosted fallback produced a job
// with these labels. Hosted jobs count against the fleet limit only when the
// limit is enabled, the repository is a hosted-overflow target that may
// overflow, and every label is the pool's hosted runs-on value. The broker
// cannot tell a job routed there by the overflow variable from one that names
// the hosted label directly, so both count.
func (s *Service) hostedOverflowPool(repository string, labels []string) (model.PoolConfig, bool) {
	if s.cfg.Broker.MaxConcurrentRunners <= 0 || len(labels) == 0 {
		return model.PoolConfig{}, false
	}
	for _, pool := range s.cfg.Pools {
		cfg := pool.HostedOverflow
		if cfg == nil || !cfg.Enabled || !containsFold(cfg.Repositories, repository) || containsFold(cfg.SelfHostedOnlyRepositories, repository) {
			continue
		}
		hosted := strings.TrimSpace(cfg.HostedValue)
		if hosted == "" {
			continue
		}
		match := true
		for _, label := range labels {
			if !strings.EqualFold(strings.TrimSpace(label), hosted) {
				match = false
				break
			}
		}
		if match {
			return pool, true
		}
	}
	return model.PoolConfig{}, false
}

func containsFold(values []string, want string) bool {
	want = strings.TrimSpace(want)
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

// HoldHostedWorkflowJob counts a queued GitHub-hosted job against the shared
// fleet limit. It reports counted=true when the job belongs to a hosted
// overflow pool. GitHub has already queued the job, so the hold is recorded
// even when the fleet is full; new reservations then wait for it to finish.
func (s *Service) HoldHostedWorkflowJob(repository string, jobID int64, labels []string) (counted bool, err error) {
	pool, ok := s.hostedOverflowPool(repository, labels)
	if !ok || s.store == nil {
		return false, nil
	}
	now := s.now()
	created, err := s.store.HoldHostedJob(store.HostedHold{
		Key:        store.HostedHoldKey(repository, jobID),
		Repository: strings.TrimSpace(repository),
		JobID:      jobID,
		Pool:       pool.Name,
		CreatedAt:  now,
		ExpiresAt:  now.Add(hostedHoldTTL),
	})
	if err != nil {
		return false, fmt.Errorf("hold hosted job %d: %w", jobID, err)
	}
	if created {
		active, _ := s.store.CountFleetActive()
		log.Printf("hosted fallback: counted job %d on %s against fleet limit (%d/%d, pool %s)", jobID, repository, active, s.cfg.Broker.MaxConcurrentRunners, pool.Name)
		s.observeState()
	}
	return true, nil
}

// ReleaseHostedWorkflowJob frees the fleet slot held for a finished hosted job.
func (s *Service) ReleaseHostedWorkflowJob(repository string, jobID int64) (bool, error) {
	if s.cfg.Broker.MaxConcurrentRunners <= 0 || s.store == nil {
		return false, nil
	}
	released, err := s.store.ReleaseHostedJob(repository, jobID)
	if err != nil {
		return false, fmt.Errorf("release hosted job %d: %w", jobID, err)
	}
	if released {
		log.Printf("hosted fallback: released job %d on %s", jobID, repository)
		s.observeState()
	}
	return released, nil
}
