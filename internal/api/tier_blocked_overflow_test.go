package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/overflow"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/scheduler"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"
)

func TestWorkflowTierBlockedClassifiedAsCapacityWait(t *testing.T) {
	err := fmt.Errorf("%w for pool %q: all backends disabled by tier policy", ErrBackendTierBlocked, "shared-shell-large")
	if !workflowCapacityError(model.AllocationRequest{WorkflowJobID: 1}, err) {
		t.Fatal("tier-blocked workflow demand must be a capacity wait")
	}
	if workflowCapacityError(model.AllocationRequest{}, err) {
		t.Fatal("API tier-blocked demand must stay fail-fast")
	}
	if queueReason(err) != "tier-blocked" {
		t.Fatalf("queue reason = %q", queueReason(err))
	}
	if queueableError(err) {
		t.Fatal("tier-blocked must not use the attempt-consuming queue")
	}
	pending := model.AllocationStatus{
		Request:  &model.AllocationRequest{WorkflowJobID: 1},
		Metadata: map[string]string{"queue_reason": "tier-blocked"},
	}
	if !waitingForWorkflowCapacity(pending) {
		t.Fatal("tier-blocked pending demand must keep its capacity wait")
	}
	for _, nonCapacity := range []error{ErrBackendRateLimited, ErrBackendBudgetExceeded, scheduler.ErrQuotaExceeded} {
		if workflowCapacityError(model.AllocationRequest{WorkflowJobID: 1}, nonCapacity) {
			t.Fatalf("non-capacity error classified as a wait: %v", nonCapacity)
		}
	}
}

type forbidProvision struct {
	testBackend
	calls int
}

func (b *forbidProvision) Provision(ctx context.Context, request model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	b.calls++
	return b.testBackend.Provision(ctx, request, allocation)
}

type overflowGitHub struct {
	private map[string]bool
	vars    map[string]string
	logs    []string
}

func (f *overflowGitHub) SetRepositoryVariable(_ context.Context, repo, name, value string) error {
	if f.vars == nil {
		f.vars = map[string]string{}
	}
	f.vars[repo+"/"+name] = value
	f.logs = append(f.logs, fmt.Sprintf("set %s=%s on %s", name, value, repo))
	return nil
}

func (f *overflowGitHub) RepositoryIsPrivate(_ context.Context, repo string) (bool, error) {
	return f.private[repo], nil
}

func (f *overflowGitHub) GetActionsBillingUsage(context.Context, string, int, int, string) (float64, float64, error) {
	return 0, 0, errors.New("billing unused")
}

func (f *overflowGitHub) MonthlyHostedMinutes(context.Context, string, time.Time, time.Time) (float64, error) {
	return 0, errors.New("minutes unused")
}

// TestTierBlockedSharedShellLargeStaysPendingAndOverflowFlips is the local
// harness for home#6022: a tier-blocked shared-shell-large webhook allocation
// stays pending, and hosted overflow flips UECB_LARGE_RUNS_ON to ubuntu-latest
// only after the allocation has waited saturateAfter (2m).
func TestTierBlockedSharedShellLargeStaysPendingAndOverflowFlips(t *testing.T) {
	const (
		poolName   model.PoolName    = "shared-shell-large"
		desktop    model.BackendName = "kubernetes-desktop-shell-large"
		homelab1   model.BackendName = "kubernetes-homelab1-shell-large"
		repository                   = "Josh-Archer/home"
		variable                     = "UECB_LARGE_RUNS_ON"
	)
	cfg := workflowQueueConfig()
	cfg.Broker.Queue.MaxAttempts = 1
	cfg.Broker.TierRouting.Enabled = true
	cfg.Broker.TierRouting.FailureMode = tier.FailureModePassThrough
	cfg.GitHub.Scope = model.GitHubScope{Type: model.GitHubScopeRepository, Owner: "Josh-Archer", Repository: "home"}
	cfg.Pools = []model.PoolConfig{{
		Name:              poolName,
		Scheduler:         "round-robin",
		WebhookJobTimeout: 45 * time.Minute,
		WebhookLabels:     []string{"self-hosted", "linux", "x64", "uecb-shared-large"},
		HostedOverflow: &model.HostedOverflowConfig{
			Enabled:         true,
			Variable:        variable,
			SelfHostedValue: "uecb-shared-large",
			HostedValue:     "ubuntu-latest",
			Repositories:    []string{repository},
			SaturateAfter:   2 * time.Minute,
			RecoverAfter:    5 * time.Minute,
			BudgetRules: []model.TierRuleConfig{{
				Name:           "github-actions-included-usage",
				UsageQuery:     "fixture",
				HardLimitRatio: 0.9,
				Action:         tier.ActionDisable,
			}},
		},
		Backends: map[model.BackendName]model.BackendConfig{
			desktop:  {Enabled: true, Healthy: true, MaxRunners: 10},
			homelab1: {Enabled: false, Healthy: true, MaxRunners: 5},
		},
	}}
	desktopBackend := &forbidProvision{testBackend: testBackend{name: desktop}}
	homelabBackend := &forbidProvision{testBackend: testBackend{name: homelab1}}
	service := NewService(cfg, backend.NewRegistry(desktopBackend, homelabBackend), nil)
	t0 := time.Date(2026, 12, 5, 2, 49, 0, 0, time.UTC)
	now := t0
	service.now = func() time.Time { return now }
	manager := tier.NewManager()
	manager.SetDecision(tier.Decision{
		Pool: poolName, Backend: desktop, State: tier.StateExceeded, Action: tier.ActionDisable, UpdatedAt: t0,
		Reason: "all backends disabled by tier policy",
	})
	manager.SetDecision(tier.Decision{
		Pool: poolName, Backend: model.HostedOverflowBudgetBackend, State: tier.StateHealthy, UpdatedAt: t0,
	})
	service.SetTierManager(manager)

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: poolName}); !errors.Is(err, ErrBackendTierBlocked) || len(service.Store().List()) != 0 {
		t.Fatalf("API allocate must fail fast with no stored demand: %v store=%d", err, len(service.Store().List()))
	}

	pending, created, err := service.AllocateForWorkflowJob(context.Background(), cfg.Pools[0], 6022, repository, []string{"uecb-shared-large"})
	if err != nil || !created {
		t.Fatalf("webhook allocate: created=%v err=%v status=%+v", created, err, pending)
	}
	if pending.State != model.StatePending || pending.Metadata["queue_reason"] != "tier-blocked" || !pending.CreatedAt.Equal(t0) || pending.SelectedBackend != "" {
		t.Fatalf("tier-blocked demand was not kept pending: %+v", pending)
	}
	if cfg.Pools[0].Backends[homelab1].Enabled {
		t.Fatal("disabled homelab1 backend was enabled")
	}
	if !strings.Contains(pending.Error, "all backends disabled by tier policy") {
		t.Fatalf("pending allocation lost the tier-policy error: %q", pending.Error)
	}
	t.Logf("t=0 state=%s queue_reason=%s created=%s backend=%q provisions=%d error=%q",
		pending.State, pending.Metadata["queue_reason"], pending.CreatedAt.Format(time.RFC3339), pending.SelectedBackend, desktopBackend.calls+homelabBackend.calls, pending.Error)

	gh := &overflowGitHub{private: map[string]bool{repository: true}}
	controller := overflow.New(cfg, gh, service.Store(), manager)
	if controller == nil {
		t.Fatal("hosted overflow controller was not created")
	}
	reconcileAt := func(at time.Time, want string, wantWaiting int) {
		t.Helper()
		now = at
		if n := service.ReconcileQueue(context.Background(), at); n == 0 {
			t.Fatalf("queue did not retry at %s", at.Sub(t0))
		}
		got, ok := service.Get(pending.ID)
		if !ok || got.State != model.StatePending || got.Attempts != 0 || !got.CreatedAt.Equal(t0) || !got.ExpiresAt.Equal(pending.ExpiresAt) {
			t.Fatalf("tier-blocked wait was not kept pending at %s: %+v", at.Sub(t0), got)
		}
		if err := controller.Reconcile(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		value := gh.vars[repository+"/"+variable]
		waiting := overflow.Waiting(service.Store().List(), poolName, at, 2*time.Minute)
		t.Logf("t=%s state=%s attempts=%d waiting=%d %s=%s sets=%v", at.Sub(t0), got.State, got.Attempts, waiting, variable, value, gh.logs)
		if waiting != wantWaiting {
			t.Fatalf("Waiting=%d, want %d", waiting, wantWaiting)
		}
		if value != want {
			t.Fatalf("%s=%q, want %q", variable, value, want)
		}
	}

	reconcileAt(t0.Add(90*time.Second), "uecb-shared-large", 0)
	reconcileAt(t0.Add(2*time.Minute), "ubuntu-latest", 1)
	reconcileAt(t0.Add(3*time.Minute), "ubuntu-latest", 1)
	if desktopBackend.calls != 0 || homelabBackend.calls != 0 {
		t.Fatalf("tier policy provisioned a backend: desktop=%d homelab1=%d", desktopBackend.calls, homelabBackend.calls)
	}
	got, _ := service.Get(pending.ID)
	if !strings.Contains(got.Error, "all backends disabled by tier policy") {
		t.Fatalf("stored tier error was cleared: %q", got.Error)
	}
}
