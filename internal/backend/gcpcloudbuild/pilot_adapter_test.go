package gcpcloudbuild

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

type pilotTestLedger struct {
	now     time.Time
	hold    store.CloudBuildHold
	claimed bool
}

func (l *pilotTestLedger) Reserve(_ context.Context, hold store.CloudBuildHold) error {
	if l.hold.Attempt != "" && l.hold != hold {
		return store.ErrCloudBuildConflict
	}
	l.hold = hold
	return nil
}

func (l *pilotTestLedger) Claim(_ context.Context, hold store.CloudBuildHold) (time.Time, error) {
	if l.hold != hold || l.claimed {
		return time.Time{}, store.ErrCloudBuildClaimed
	}
	l.claimed = true
	return l.now.Add(time.Minute), nil
}

func TestPilotAdapterLostCreateIsObservedNotReplayed(t *testing.T) {
	ctx := context.Background()
	shape, proof, now := candidate()
	win := store.CloudBuildWindow{ID: "fixture-window", Account: proof.BillingAccount,
		Opens: proof.WindowStartsAt, Closes: proof.WindowEndsAt, Checked: proof.CheckedAt,
		ProofExpiry: now.Add(time.Minute), AllowanceSeconds: proof.OpeningAllowanceSeconds}
	ledger := &pilotTestLedger{now: now}
	creates, lists, gets := 0, 0, 0
	client := fixture(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "cloudbilling.googleapis.com":
			if r.Method != http.MethodGet || r.URL.Path != "/v1/projects/pilot-project/billingInfo" ||
				r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer fake-token" {
				t.Fatalf("unsafe billing request: %s %s", r.Method, r.URL)
			}
			return reply(200, billingInfoFixture), nil
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/pilot-project/locations/us-central1/builds":
			creates++
			if !ledger.claimed || ledger.hold.BillableSeconds != 150 || ledger.hold.RequestSHA == ([32]byte{}) {
				t.Fatal("missing durable claim")
			}
			return nil, errors.New("lost ack fixture")
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/pilot-project/locations/us-central1/builds":
			lists++
			return reply(200, `{"builds":[`+responseBuild("WORKING")+`]}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/pilot-project/locations/us-central1/builds/"+exampleBuild:
			gets++
			return reply(200, responseBuild("SUCCESS")), nil
		default:
			t.Fatalf("unexpected provider operation: %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	})
	adapter, err := newPilotAdapter(client, ledger, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.startFixed(ctx, exampleAttempt, shape, proof, win); !errors.Is(err, errUncertain) {
		t.Fatalf("lost ack did not remain uncertain: %v", err)
	}
	// A fresh adapter using the same durable claim does not create again.
	restarted, _ := newPilotAdapter(client, ledger, func() time.Time { return now })
	if _, err := restarted.startFixed(ctx, exampleAttempt, shape, proof, win); !errors.Is(err, errUncertain) {
		t.Fatalf("repeat did not stay fenced: %v", err)
	}
	got, err := restarted.observe(ctx, exampleAttempt, "")
	if err != nil || !got.terminal() || got.ID != exampleBuild || creates != 1 || lists != 1 || gets != 1 {
		t.Fatalf("observed=%+v err=%v creates=%d lists=%d gets=%d", got, err, creates, lists, gets)
	}
	if !ledger.claimed {
		t.Fatal("observation cannot release the hold")
	}
}

func TestPilotAdapterRejectsUnboundOrExpiredWindow(t *testing.T) {
	shape, proof, now := candidate()
	client := fixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("unbound window reached provider")
		return nil, nil
	})
	ledger := &pilotTestLedger{now: now}
	a, _ := newPilotAdapter(client, ledger, func() time.Time { return now })
	win := store.CloudBuildWindow{ID: "fixture-window", Account: proof.BillingAccount,
		Opens: proof.WindowStartsAt, Closes: proof.WindowEndsAt, Checked: proof.CheckedAt,
		ProofExpiry: now, AllowanceSeconds: proof.OpeningAllowanceSeconds}
	if _, err := a.startFixed(context.Background(), exampleAttempt, shape, proof, win); err != ErrUnverified {
		t.Fatalf("unexpected error: %v", err)
	}
	if ledger.hold.Attempt != "" {
		t.Fatal("unbound window reserved allowance")
	}
}

const billingInfoFixture = `{"name":"projects/pilot-project/billingInfo","projectId":"pilot-project","billingAccountName":"billingAccounts/AAAAAA-AAAAAA-AAAAAA","billingEnabled":true}`

func TestPilotRejectsUnverifiedBillingBindingBeforeClaim(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"different-account", 200, strings.ReplaceAll(billingInfoFixture, "AAAAAA-AAAAAA-AAAAAA", "BBBBBB-BBBBBB-BBBBBB")},
		{"wrong-project", 200, strings.ReplaceAll(billingInfoFixture, "pilot-project", "other-project")},
		{"disabled", 200, strings.ReplaceAll(billingInfoFixture, "true", "false")},
		{"bad-type", 200, strings.ReplaceAll(billingInfoFixture, "true", `"true"`)},
		{"missing-project", 200, strings.ReplaceAll(billingInfoFixture, `"projectId":"pilot-project",`, "")},
		{"duplicate-enabled", 200, strings.ReplaceAll(billingInfoFixture, `"billingEnabled":true`, `"billingEnabled":false,"billingEnabled":true`)},
		{"trailing-object", 200, billingInfoFixture + "{}"},
		{"oversized", 200, billingInfoFixture + strings.Repeat(" ", maxBillingInfoBytes)},
		{"denied", 403, billingInfoFixture},
		{"redirect", 302, billingInfoFixture},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shape, proof, now := candidate()
			win := store.CloudBuildWindow{ID: "fixture-window", Account: proof.BillingAccount,
				Opens: proof.WindowStartsAt, Closes: proof.WindowEndsAt, Checked: proof.CheckedAt,
				ProofExpiry: now.Add(time.Minute), AllowanceSeconds: proof.OpeningAllowanceSeconds}
			ledger := &pilotTestLedger{now: now}
			calls := 0
			client := fixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls != 1 || r.URL.Host != "cloudbilling.googleapis.com" || r.Method != http.MethodGet {
					t.Fatalf("unverified payer reached %s %s", r.Method, r.URL.Host)
				}
				resp := reply(tc.status, tc.body)
				if tc.status == 302 {
					resp.Header.Set("Location", "https://example.test/untrusted")
				}
				return resp, nil
			})
			a, _ := newPilotAdapter(client, ledger, func() time.Time { return now })
			if _, err := a.startFixed(context.Background(), exampleAttempt, shape, proof, win); err != ErrUnverified {
				t.Fatalf("unexpected error: %v", err)
			}
			if ledger.hold.Attempt != "" || calls != 1 {
				t.Fatal("unexpected claim or provider activity after billing refusal")
			}
		})
	}
}

func TestPilotRejectsWindowExpiredDuringPayerRead(t *testing.T) {
	shape, proof, now := candidate()
	win := store.CloudBuildWindow{ID: "fixture-window", Account: proof.BillingAccount,
		Opens: proof.WindowStartsAt, Closes: proof.WindowEndsAt, Checked: proof.CheckedAt,
		ProofExpiry: now.Add(time.Second), AllowanceSeconds: proof.OpeningAllowanceSeconds}
	ledger := &pilotTestLedger{now: now}
	clock := now
	client := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "cloudbilling.googleapis.com" {
			t.Fatal("late proof reached build service")
		}
		clock = win.ProofExpiry
		return reply(200, billingInfoFixture), nil
	})
	a, _ := newPilotAdapter(client, ledger, func() time.Time { return clock })
	if _, err := a.startFixed(context.Background(), exampleAttempt, shape, proof, win); err != ErrUnverified {
		t.Fatalf("unexpected error: %v", err)
	}
	if ledger.hold.Attempt != "" {
		t.Fatal("late proof reserved allowance")
	}
}
