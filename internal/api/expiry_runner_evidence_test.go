package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestSweepExpiredLogsRunnerEvidenceSeparatelyFromDeadline(t *testing.T) {
	for _, tt := range []struct {
		name, evidence, reason  string
		static, register, claim bool
		deadline                time.Duration
	}{
		{name: "registration deadline without observation", evidence: "no_registration_or_claim", reason: "unregistered", deadline: 30 * time.Minute},
		{name: "job deadline before registration deadline", evidence: "no_registration_or_claim", reason: "stale_label_without_finalize", deadline: time.Minute},
		{name: "job deadline with registration only", evidence: "registered_unclaimed", reason: "stale_label_without_finalize", register: true, deadline: time.Minute},
		{name: "job deadline after claim", evidence: "claimed", reason: "stale_label_without_finalize", claim: true, deadline: time.Minute},
		{name: "static label is not proof of registration", evidence: "static_label_unclaimed", reason: "stale_label_without_finalize", static: true, deadline: time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := captureLogOutput(t)
			cfg := config.Default()
			cfg.Broker.RegistrationTimeout = 5 * time.Minute
			if tt.static {
				for _, p := range cfg.Pools {
					if p.Name == model.PoolFull {
						c := p.Backends[model.BackendARC]
						c.RunnerLabel = "static-fixture"
						p.Backends[model.BackendARC] = c
					}
				}
			}
			service := NewService(cfg, backend.NewRegistry(testBackend{name: model.BackendARC}), nil)
			now := time.Unix(1000, 0)
			service.now = func() time.Time { return now }
			allocation, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull, JobTimeout: tt.deadline})
			if err != nil {
				t.Fatal(err)
			}
			if tt.register {
				if _, _, err := service.Register(context.Background(), allocation.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tt.claim {
				if _, _, err := service.Claim(context.Background(), allocation.ID); err != nil {
					t.Fatal(err)
				}
			}
			sweepAfter := 2 * time.Minute
			if tt.reason == "unregistered" {
				sweepAfter = 6 * time.Minute
			}
			if n := service.SweepExpired(now.Add(sweepAfter)); n != 1 {
				t.Fatalf("swept %d, want 1: %s", n, output)
			}
			for _, line := range strings.Split(output.String(), "\n") {
				if strings.Contains(line, "event=allocation_expired ") &&
					strings.Contains(line, "allocation_id="+allocation.ID+" ") &&
					strings.Contains(line, "reason="+tt.reason+" ") &&
					strings.Contains(line, "runner_evidence="+tt.evidence) {
					return
				}
			}
			t.Fatalf("missing evidence %q and reason %q on one expiry event: %s", tt.evidence, tt.reason, output)
		})
	}
}
