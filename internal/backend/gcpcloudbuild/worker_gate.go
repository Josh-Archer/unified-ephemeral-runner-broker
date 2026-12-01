package gcpcloudbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

const pilotAudience = "uecb-cloud-build-runner-pilot"

func workerAudience(buildName, attempt string) string {
	sum := sha256.Sum256([]byte(buildName + "\x00" + attempt))
	return pilotAudience + "/" + hex.EncodeToString(sum[:])
}

// workerBinding comes from trusted launch state, not from the build's request.
type workerBinding struct {
	Hold           store.CloudBuildHold
	BuildID        string
	WorkerSubject  string // immutable provider principal unique to this attempt
	WorkerIdentity string // service account bound to the actual build submission
}

// workerEvidence is a result from an independent provider verifier. An email,
// build tag or build ID copied from an untrusted request is not attestation.
type workerEvidence struct {
	Audience, WorkerSubject, WorkerIdentity string
	BuildName, Attempt                      string
	Issued, Expires                         time.Time
}

// Very intentionally no production verifier implements this interface yet.
type workerVerifier interface {
	VerifyExecutingBuild(context.Context, string, string) (workerEvidence, error)
}

type workerClaimer interface {
	ClaimCloudBuildWorker(context.Context, store.CloudBuildWorkerClaim) error
}

// workerGate only claims eligibility to mint a single ephemeral registration.
// No GitHub key is accepted, logged, returned or sent by this slice.
type workerGate struct {
	client   *lifecycle
	verifier workerVerifier
	claims   workerClaimer
	now      func() time.Time
}

func (g workerGate) claim(ctx context.Context, binding workerBinding, assertion string) error {
	if g.client == nil || g.verifier == nil || g.claims == nil || g.now == nil ||
		!objectID.MatchString(binding.BuildID) || !objectID.MatchString(binding.Hold.Attempt) ||
		binding.WorkerSubject == "" || binding.WorkerIdentity != g.client.serviceAccount ||
		len(assertion) == 0 || len(assertion) > 16384 {
		return ErrUnverified
	}
	wantName := g.client.base()[len("/v1/"):] + "/" + binding.BuildID
	audience := workerAudience(wantName, binding.Hold.Attempt)
	got, err := g.verifier.VerifyExecutingBuild(ctx, assertion, audience)
	now := g.now()
	if err != nil || got.Audience != audience || got.Attempt != binding.Hold.Attempt ||
		got.WorkerSubject != binding.WorkerSubject || got.WorkerIdentity != binding.WorkerIdentity ||
		got.BuildName != wantName || got.Issued.IsZero() || now.Before(got.Issued) ||
		now.Sub(got.Issued) > time.Minute || !now.Before(got.Expires) {
		return ErrUnverified
	}
	// Check the provider independently, even when attestation is valid.
	build, err := g.client.workerStatus(ctx, binding.BuildID, binding.Hold.Attempt, binding.Hold.RequestSHA)
	if err != nil || build.Project != g.client.project || build.Status != "WORKING" ||
		build.ServiceAccount != "projects/"+g.client.project+"/serviceAccounts/"+binding.WorkerIdentity {
		return ErrUnverified
	}
	expires := now.Add(30 * time.Second)
	if got.Expires.Before(expires) {
		expires = got.Expires
	}
	if beforeClaim := g.now(); beforeClaim.Before(now) || !beforeClaim.Before(expires) {
		return ErrUnverified
	}
	if err := g.claims.ClaimCloudBuildWorker(ctx, store.CloudBuildWorkerClaim{
		Hold: binding.Hold, BuildName: wantName, WorkerSubject: binding.WorkerSubject, Expires: expires,
	}); err != nil {
		// A failed or ambiguous claim never authorizes credential minting.
		return ErrUnverified
	}
	// If storage or an index conflict took too long, consume the attempt
	// but do not issue a credential under an expired proof.
	if afterClaim := g.now(); afterClaim.Before(now) || !afterClaim.Before(expires) {
		return ErrUnverified
	}
	return nil
}
