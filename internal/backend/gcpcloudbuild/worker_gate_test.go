package gcpcloudbuild

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

type testWorkerVerifier func(context.Context, string, string) (workerEvidence, error)

func (f testWorkerVerifier) VerifyExecutingBuild(ctx context.Context, assertion, audience string) (workerEvidence, error) {
	return f(ctx, assertion, audience)
}

type testWorkerClaims func(context.Context, store.CloudBuildWorkerClaim) error

func (f testWorkerClaims) ClaimCloudBuildWorker(ctx context.Context, c store.CloudBuildWorkerClaim) error {
	return f(ctx, c)
}

func TestCloudBuildWorkerGateRequiresTwoProofsAndConsumesOnce(t *testing.T) {
	_, account, now := candidate()
	principal := "123456789012345678901"
	sa := "pilot-runner@pilot-project.iam.gserviceaccount.com"
	build := "projects/pilot-project/locations/us-central1/builds/" + exampleBuild
	binding := workerBinding{
		Hold: store.CloudBuildHold{Attempt: exampleAttempt, Account: account.BillingAccount,
			WindowID: "fixture", RequestSHA: sha256.Sum256([]byte("fixture")), BillableSeconds: 150, QueueSeconds: 60},
		BuildID: exampleBuild, WorkerSubject: principal, WorkerIdentity: sa,
	}
	evidence := workerEvidence{Audience: workerAudience(build, exampleAttempt), WorkerSubject: principal, WorkerIdentity: sa,
		BuildName: build, Attempt: exampleAttempt, Issued: now.Add(-time.Second), Expires: now.Add(time.Minute)}
	wantProviderSA := "projects/pilot-project/serviceAccounts/" + sa
	for name, tc := range map[string]struct {
		alter                      func(*workerEvidence)
		providerSA, providerStatus string
		valid                      bool
	}{
		"success and replay rejected": {providerSA: wantProviderSA, providerStatus: "WORKING", valid: true},
		"unbound build":               {alter: func(e *workerEvidence) { e.BuildName += "-other" }},
		"only service email":          {alter: func(e *workerEvidence) { e.WorkerSubject = "" }},
		"wrong audience":              {alter: func(e *workerEvidence) { e.Audience = "other" }},
		"expired assertion":           {alter: func(e *workerEvidence) { e.Expires = now }},
		"wrong attempt":               {alter: func(e *workerEvidence) { e.Attempt = exampleBuild }},
		"wrong live principal":        {providerSA: wantProviderSA + "-other", providerStatus: "WORKING"},
		"terminal build":              {providerSA: wantProviderSA, providerStatus: "SUCCESS"},
	} {
		t.Run(name, func(t *testing.T) {
			gets, claims := 0, 0
			provider := fixture(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+exampleBuild) {
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
				}
				gets++
				if tc.providerSA == "" {
					t.Fatal("unverified assertion reached provider")
				}
				return reply(200, strings.TrimSuffix(responseBuild(tc.providerStatus), "}")+`,"serviceAccount":"`+tc.providerSA+`"}`), nil
			})
			gate := workerGate{client: provider, now: func() time.Time { return now },
				verifier: testWorkerVerifier(func(_ context.Context, asserted, aud string) (workerEvidence, error) {
					if asserted != "synthetic assertion" || aud != workerAudience(build, exampleAttempt) {
						t.Fatal("wrong verifier scope")
					}
					copy := evidence
					if tc.alter != nil {
						tc.alter(&copy)
					}
					return copy, nil
				}),
				claims: testWorkerClaims(func(_ context.Context, c store.CloudBuildWorkerClaim) error {
					claims++
					if !tc.valid || c.Hold != binding.Hold || c.BuildName != build || c.WorkerSubject != principal ||
						!c.Expires.Equal(now.Add(30*time.Second)) {
						t.Fatal("unexpected claim")
					}
					if claims > 1 {
						return store.ErrCloudBuildClaimed
					}
					return nil
				}),
			}
			err := gate.claim(context.Background(), binding, "synthetic assertion")
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.valid {
				if err := gate.claim(context.Background(), binding, "synthetic assertion"); err != ErrUnverified || claims != 2 || gets != 2 {
					t.Fatalf("replay check err=%v claims=%d gets=%d", err, claims, gets)
				}
			} else if claims != 0 {
				t.Fatal("invalid worker consumed claim")
			}
		})
	}
}
