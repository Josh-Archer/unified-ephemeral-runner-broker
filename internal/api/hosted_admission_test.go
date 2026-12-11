package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func hostedFallbackHarness(t *testing.T, fleetLimit int) *webhookHarness {
	t.Helper()
	h := newWebhookHarness(t, true)
	h.service.cfg.Broker.MaxConcurrentRunners = fleetLimit
	for i := range h.service.cfg.Pools {
		if h.service.cfg.Pools[i].Name != model.PoolFull {
			continue
		}
		h.service.cfg.Pools[i].HostedOverflow = &model.HostedOverflowConfig{
			Enabled:                    true,
			Variable:                   "UECB_FULL_RUNS_ON",
			SelfHostedValue:            "uecb-full",
			HostedValue:                "ubuntu-latest",
			Repositories:               []string{"my-org/home", "my-org/pinned"},
			SelfHostedOnlyRepositories: []string{"my-org/pinned"},
		}
	}
	return h
}

func fleetUsed(t *testing.T, h *webhookHarness) int {
	t.Helper()
	n, err := h.service.Store().CountFleetActive()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHostedFallbackJobsHoldFleetSlotsUntilCompleted(t *testing.T) {
	h := hostedFallbackHarness(t, 2)

	for i, id := range []int64{7001, 7002} {
		rec := h.send("workflow_job", "hq"+string(rune('a'+i)), jobBody("queued", id, "", "ubuntu-latest"))
		if rec.Code != http.StatusAccepted || h.activeCount() != 0 {
			t.Fatalf("hosted job %d: got %d %s", id, rec.Code, rec.Body)
		}
	}
	if got := fleetUsed(t, h); got != 2 {
		t.Fatalf("fleet usage = %d, want one slot per hosted job", got)
	}
	// A redelivery of the same queued event does not take a second slot.
	h.send("workflow_job", "hq-again", jobBody("queued", 7001, "", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 2 {
		t.Fatalf("fleet usage after redelivery = %d, want 2", got)
	}

	// The fleet is full of hosted work, so a self-hosted job cannot start.
	h.send("workflow_job", "sq1", jobBody("queued", 7100, "", "self-hosted", "uecb-full"))
	if allocation, ok := h.service.findByWorkflowJobID(7100); ok && allocation.State == model.StateReady {
		t.Fatalf("self-hosted job started beyond the fleet limit: %+v", allocation)
	}

	// Each completed hosted job frees exactly one slot.
	h.send("workflow_job", "hc1", jobBody("completed", 7001, "success", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 1 {
		t.Fatalf("fleet usage after one hosted job finished = %d, want 1", got)
	}
	h.send("workflow_job", "hc2", jobBody("completed", 7002, "failure", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 0 {
		t.Fatalf("fleet usage after both hosted jobs finished = %d, want 0", got)
	}
	h.send("workflow_job", "sq2", jobBody("queued", 7101, "", "self-hosted", "uecb-full"))
	if allocation, ok := h.service.findByWorkflowJobID(7101); !ok || allocation.State != model.StateReady {
		t.Fatalf("self-hosted job after the hosted jobs finished = %+v ok=%v", allocation, ok)
	}
}

func TestHostedFallbackSharesSlotsWithBrokerRunners(t *testing.T) {
	h := hostedFallbackHarness(t, 2)
	h.send("workflow_job", "sq1", jobBody("queued", 7200, "", "self-hosted", "uecb-full"))
	h.send("workflow_job", "hq1", jobBody("queued", 7201, "", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 2 {
		t.Fatalf("fleet usage = %d, want a runner and a hosted job", got)
	}
	h.send("workflow_job", "sq2", jobBody("queued", 7202, "", "self-hosted", "uecb-full"))
	if allocation, ok := h.service.findByWorkflowJobID(7202); ok && allocation.State == model.StateReady {
		t.Fatalf("third job started with the fleet full: %+v", allocation)
	}
	// GitHub already queued the hosted job, so it is counted even past the limit.
	h.send("workflow_job", "hq2", jobBody("queued", 7203, "", "ubuntu-latest"))
	if got := fleetUsed(t, h); got != 3 {
		t.Fatalf("fleet usage = %d, want the late hosted job counted", got)
	}
}

func TestHostedFallbackCountsOnlyManagedHostedJobs(t *testing.T) {
	cases := []struct {
		name  string
		limit int
		repo  string
		label string
	}{
		{"limit disabled", 0, "my-org/home", "ubuntu-latest"},
		{"self-hosted-only repository", 2, "my-org/pinned", "ubuntu-latest"},
		{"repository without overflow", 2, "my-org/other", "ubuntu-latest"},
		{"unrelated hosted label", 2, "my-org/home", "windows-latest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := hostedFallbackHarness(t, tc.limit)
			h.service.cfg.GitHub.Scope = model.GitHubScope{Type: model.GitHubScopeOwner, Owner: "my-org"}
			body := strings.Replace(jobBody("queued", 7300, "", tc.label), "my-org/home", tc.repo, 1)
			h.send("workflow_job", "x1", body)
			if got := fleetUsed(t, h); got != 0 {
				t.Fatalf("fleet usage = %d, want the job left uncounted", got)
			}
		})
	}
}
