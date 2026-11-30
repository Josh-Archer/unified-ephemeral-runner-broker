package gcpcloudbuild

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

type ledgerFixture struct {
	held   store.CloudBuildHold
	cutoff time.Time
	claims int
}

func (l *ledgerFixture) Reserve(_ context.Context, h store.CloudBuildHold) error {
	if l.held != (store.CloudBuildHold{}) && l.held != h {
		return ErrUnverified
	}
	l.held = h
	return nil
}
func (l *ledgerFixture) Claim(_ context.Context, h store.CloudBuildHold) (time.Time, error) {
	if l.claims != 0 || l.held != h {
		return time.Time{}, ErrUnverified
	}
	l.claims++
	return l.cutoff, nil
}

type testTokens func(context.Context) (string, error)

func (f testTokens) Token(ctx context.Context) (string, error) { return f(ctx) }
func approvedWindow(p AccountProof) store.CloudBuildWindow {
	return store.CloudBuildWindow{Account: p.BillingAccount, ID: "verified-window",
		Opens: p.WindowStartsAt, Closes: p.WindowEndsAt, Checked: p.CheckedAt,
		ProofExpiry: p.CheckedAt.Add(time.Minute), AllowanceSeconds: p.OpeningAllowanceSeconds}
}

func TestLedgerHandoffBindsWireDigestAndOneShotClaim(t *testing.T) {
	s, p, now := candidate()
	ledger := &ledgerFixture{cutoff: now.Add(time.Minute)}
	sent := 0
	l := fixture(t, func(r *http.Request) (*http.Response, error) {
		sent++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(append([]byte(r.URL.String()+"\x00"), raw...))
		if ledger.claims != 1 || ledger.held.RequestSHA != digest || ledger.held.Account != p.BillingAccount ||
			ledger.held.WindowID != "verified-window" || ledger.held.QueueSeconds != 60 || ledger.held.BillableSeconds != 150 {
			t.Fatalf("POST preceded exact hold/claim: %+v", ledger.held)
		}
		return nil, errors.New("no acknowledgement")
	})
	for i := 0; i < 2; i++ {
		if _, err := l.submit(context.Background(), exampleAttempt, s, p, func() time.Time { return now }, bindCreateLedger(ledger, approvedWindow(p))); !errors.Is(err, errUncertain) {
			t.Fatal(err)
		}
	}
	if sent != 1 || ledger.claims != 1 {
		t.Fatalf("send/claim: %d/%d", sent, ledger.claims)
	}
}

func TestLedgerDeadlineRecheckedAfterTokenAndRejectsMismatchedWindow(t *testing.T) {
	s, p, now := candidate()
	window := approvedWindow(p)
	ledger := &ledgerFixture{cutoff: now.Add(time.Minute)}
	l := fixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("sent despite invalid deadline or proof")
		return nil, nil
	})
	l.tokens = testTokens(func(context.Context) (string, error) { now = ledger.cutoff; return "fake-token", nil })
	bad := window
	bad.AllowanceSeconds++
	clock := func() time.Time { return now }
	if _, err := l.submit(context.Background(), exampleAttempt, s, p, clock, bindCreateLedger(ledger, bad)); !errors.Is(err, errUncertain) || ledger.claims != 0 {
		t.Fatal(err)
	}
	if _, err := l.submit(context.Background(), exampleAttempt, s, p, clock, bindCreateLedger(ledger, window)); !errors.Is(err, errUncertain) || ledger.claims != 1 {
		t.Fatalf("deadline proof: calls=%d err=%v", ledger.claims, err)
	}
}
