package gcpcloudbuild

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

type exclusiveFixture func(context.Context, string, string) (workerEvidence, error)

func (f exclusiveFixture) ResolveExclusiveBuildPrincipal(ctx context.Context, sub, aud string) (workerEvidence, error) {
	return f(ctx, sub, aud)
}

func TestGoogleWorkerVerifierRequiresSignatureAndExclusiveLease(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	_, _, now := candidate()
	build := "projects/pilot-project/locations/us-central1/builds/" + exampleBuild
	aud := workerAudience(build, exampleAttempt)
	if aud == workerAudience(build, exampleBuild) {
		t.Fatal("attempt audiences must not match")
	}
	subject := "123456789012345678901"
	email := "pilot-runner@pilot-project.iam.gserviceaccount.com"
	encode := base64.RawURLEncoding.EncodeToString
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kid": "fixture", "kty": "RSA", "use": "sig", "alg": "RS256",
		"n": encode(key.N.Bytes()), "e": "AQAB",
	}}})
	claims := googleTokenClaims{Issuer: googleWorkerIssuer, Audience: aud, Subject: subject,
		Authorized: subject, Email: email, EmailVerified: true,
		Issued: now.Add(-time.Second).Unix(), Expires: now.Add(time.Hour).Unix()}
	sign := func(c googleTokenClaims) string {
		body, _ := json.Marshal(c)
		data := encode([]byte(`{"alg":"RS256","kid":"fixture"}`)) + "." + encode(body)
		digest := sha256.Sum256([]byte(data))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return data + "." + encode(sig)
	}
	for _, tc := range []struct {
		name                                            string
		change                                          func(*googleTokenClaims)
		tamper, noLease, wrongIdentity, redirect, valid bool
	}{
		{name: "exact signed and independently bound lease", valid: true},
		{name: "wrong audience", change: func(c *googleTokenClaims) { c.Audience = pilotAudience }},
		{name: "token subject and authorized party differ", change: func(c *googleTokenClaims) { c.Authorized = "7" }},
		{name: "stale token", change: func(c *googleTokenClaims) { c.Issued = now.Add(-2 * time.Minute).Unix() }},
		{name: "forged token", tamper: true},
		{name: "service account without exclusive build lease", noLease: true},
		{name: "verified lease identity mismatch", wrongIdentity: true},
		{name: "key source redirect rejected", redirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyReads, leaseReads := 0, 0
			v, err := newGoogleWorkerVerifier(fakeRoundtrip(func(req *http.Request) (*http.Response, error) {
				keyReads++
				if req.Method != http.MethodGet || req.URL.String() != googleWorkerJWKS || req.Header.Get("Authorization") != "" {
					t.Fatalf("incorrect key lookup: %s", req.URL)
				}
				if tc.redirect {
					res := reply(http.StatusFound, "")
					res.Header.Set("Location", "https://fixture.invalid/keys")
					return res, nil
				}
				return reply(http.StatusOK, string(jwks)), nil
			}), exclusiveFixture(func(_ context.Context, gotSub, gotAud string) (workerEvidence, error) {
				leaseReads++
				if gotSub != subject || gotAud != aud {
					t.Fatal("wrong lease lookup")
				}
				if tc.noLease {
					return workerEvidence{}, errors.New("fixture has no lease")
				}
				id := email
				if tc.wrongIdentity {
					id = "other@pilot-project.iam.gserviceaccount.com"
				}
				return workerEvidence{Audience: aud, WorkerSubject: subject, WorkerIdentity: id,
					BuildName: build, Attempt: exampleAttempt, Expires: now.Add(15 * time.Second)}, nil
			}), func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			copy := claims
			if tc.change != nil {
				tc.change(&copy)
			}
			token := sign(copy)
			if tc.tamper {
				at := len(token) - 6
				token = token[:at] + map[bool]string{true: "B", false: "A"}[token[at] == 'A'] + token[at+1:]
			}
			got, err := v.VerifyExecutingBuild(context.Background(), token, aud)
			if tc.valid {
				if err != nil || got.BuildName != build || got.Attempt != exampleAttempt ||
					!got.Expires.Equal(now.Add(15*time.Second)) || keyReads != 1 || leaseReads != 1 {
					t.Fatalf("verified=%+v err=%v key=%d lease=%d", got, err, keyReads, leaseReads)
				}
			} else if err != ErrUnverified {
				t.Fatalf("ineligible evidence accepted: %+v err=%v", got, err)
			}
			if (tc.tamper || tc.redirect || tc.change != nil) && leaseReads != 0 {
				t.Fatal("unverified token reached lease resolver")
			}
		})
	}
}
