package gcpcloudbuild

import (
	"context"
	"encoding/json"
	"io"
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
	shape, account, now := candidate()
	principal := exampleWorkerSubject
	sa := exampleWorkerEmail
	build := "projects/pilot-project/locations/us-central1/builds/" + exampleBuild
	binding := workerBinding{
		Hold: store.CloudBuildHold{Attempt: exampleAttempt, Account: account.BillingAccount,
			WindowID: "fixture", BillableSeconds: 150, QueueSeconds: 60},
		BuildID: exampleBuild, WorkerSubject: principal, WorkerIdentity: sa,
	}
	evidence := workerEvidence{Audience: workerAudience(build, exampleAttempt), WorkerSubject: principal, WorkerIdentity: sa,
		BuildName: build, Attempt: exampleAttempt, Issued: now.Add(-time.Second), Expires: now.Add(time.Minute)}
	wantProviderSA := "projects/pilot-project/serviceAccounts/" + principal
	var submitted map[string]any
	submitter := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		wire, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(wire, &submitted) != nil {
			t.Fatalf("cannot read submitted fixture body: %v", err)
		}
		if submitted["serviceAccount"] != wantProviderSA {
			t.Fatalf("build must submit exact immutable principal: got %q", submitted["serviceAccount"])
		}
		return reply(200, `{"metadata":{"build":`+responseBuild("QUEUED")+`}}`), nil
	})
	if _, err := submitter.submit(context.Background(), exampleAttempt, shape, account, func() time.Time { return now },
		func(_ context.Context, _ string, _ Hold, digest [32]byte) (time.Time, error) {
			binding.Hold.RequestSHA = digest
			return now.Add(time.Minute), nil
		}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		alter                      func(*workerEvidence)
		providerSA, providerStatus string
		mutate                     func(map[string]any)
		valid                      bool
	}{
		"success and replay rejected": {providerSA: wantProviderSA, providerStatus: "WORKING", valid: true},
		"unbound build":               {alter: func(e *workerEvidence) { e.BuildName += "-other" }},
		"only service email":          {alter: func(e *workerEvidence) { e.WorkerSubject = "" }},
		"wrong audience":              {alter: func(e *workerEvidence) { e.Audience = "other" }},
		"expired assertion":           {alter: func(e *workerEvidence) { e.Expires = now }},
		"wrong attempt":               {alter: func(e *workerEvidence) { e.Attempt = exampleBuild }},
		"email used as provider ID":   {providerSA: "projects/pilot-project/serviceAccounts/" + sa, providerStatus: "WORKING"},
		"wrong live principal":        {providerSA: wantProviderSA + "-other", providerStatus: "WORKING"},
		"terminal build":              {providerSA: wantProviderSA, providerStatus: "SUCCESS"},
		"changed script":              {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) { spec["steps"].([]any)[0].(map[string]any)["script"] = "echo no" }},
		"changed image": {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) {
			spec["steps"].([]any)[0].(map[string]any)["name"] = "example.test/different"
		}},
		"added source":    {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) { spec["source"] = map[string]any{"repoSource": "other"} }},
		"paid pool added": {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) { spec["options"].(map[string]any)["pool"] = map[string]any{"name": "other"} }},
		"longer timeout":  {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) { spec["timeout"] = "900s" }},
		"unknown input":   {providerSA: wantProviderSA, providerStatus: "WORKING", mutate: func(spec map[string]any) { spec["runtimeProfile"] = map[string]any{"override": true} }},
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
				wire, _ := json.Marshal(submitted)
				var got map[string]any
				if json.Unmarshal(wire, &got) != nil || json.Unmarshal([]byte(responseBuild(tc.providerStatus)), &got) != nil {
					t.Fatal("fixture JSON invalid")
				}
				got["serviceAccount"] = tc.providerSA
				got["timing"] = map[string]any{"BUILD": map[string]any{"startTime": now.Format(time.RFC3339)}}
				got["steps"].([]any)[0].(map[string]any)["pullTiming"] = map[string]any{"startTime": now.Format(time.RFC3339)}
				if tc.mutate != nil {
					tc.mutate(got)
				}
				data, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				return reply(200, string(data)), nil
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
