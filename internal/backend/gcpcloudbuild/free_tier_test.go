package gcpcloudbuild

import (
	"testing"
	"time"
)

func TestCloudBuildFreeTierShapeAndHold(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	now := t0.Add(time.Hour)
	eligible := Shape{MachineType: "E2_STANDARD_2", DiskGiB: 100, ExecutionTimeout: 90*time.Second + time.Millisecond, QueueTTL: 5 * time.Minute, BilledPadding: time.Minute, DefaultPoolPinned: true, NoAncillaryChargesProven: true}
	good := AccountProof{BillingAccount: "billingAccounts/AAAAAA-AAAAAA-AAAAAA", WindowStartsAt: t0, WindowEndsAt: t0.AddDate(0, 1, 0), CheckedAt: now, OpeningAllowanceSeconds: 151, ExclusiveLaunchAndBudgetControl: true}
	hold, err := PlanHold(eligible, good, now)
	if err != nil || hold.BillableSeconds != 151 {
		t.Fatalf("hold=%+v err=%v; queue time must not be billed", hold, err)
	}
	cases := map[string]func(*Shape, *AccountProof, *time.Time){
		"paid machine": func(s *Shape, _ *AccountProof, _ *time.Time) { s.MachineType = "e2-highcpu-8" },
		"private pool": func(s *Shape, _ *AccountProof, _ *time.Time) {
			s.WorkerPool = "projects/x/locations/y/workerPools/private"
		},
		"unknown shape":      func(s *Shape, _ *AccountProof, _ *time.Time) { s.DefaultPoolPinned = false },
		"disk overage":       func(s *Shape, _ *AccountProof, _ *time.Time) { s.DiskGiB = 101 },
		"ancillaries":        func(s *Shape, _ *AccountProof, _ *time.Time) { s.NoAncillaryChargesProven = false },
		"unknown accounting": func(_ *Shape, p *AccountProof, _ *time.Time) { p.ExclusiveLaunchAndBudgetControl = false },
		"stale proof":        func(_ *Shape, p *AccountProof, _ *time.Time) { p.CheckedAt = p.CheckedAt.Add(-6 * time.Minute) },
		"future proof":       func(_ *Shape, p *AccountProof, _ *time.Time) { p.CheckedAt = p.CheckedAt.Add(time.Second) },
		"too little":         func(_ *Shape, p *AccountProof, _ *time.Time) { p.OpeningAllowanceSeconds-- },
		"beyond free":        func(_ *Shape, p *AccountProof, _ *time.Time) { p.OpeningAllowanceSeconds = MonthlyCeilingSeconds + 1 },
		"queued across billing window": func(_ *Shape, p *AccountProof, n *time.Time) {
			*n = p.WindowEndsAt.Add(-3 * time.Minute)
			p.CheckedAt = *n
		},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			s, p, n := eligible, good, now
			f(&s, &p, &n)
			if _, err := PlanHold(s, p, n); err != ErrUnverified {
				t.Fatalf("want hard deny, got %v", err)
			}
		})
	}
}
