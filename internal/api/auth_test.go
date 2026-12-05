package api

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestVerifyTokenAcceptsSignedGitHubOIDCToken(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuer(t, key, "test-key")
	now := time.Unix(2000, 0)
	token := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss: issuer.URL,
		Aud: "uecb-broker",
		Sub: "repo:example/repo:ref",
		Exp: now.Add(time.Hour).Unix(),
		Nbf: now.Add(-time.Minute).Unix(),
	})

	verifier := NewOIDCVerifier()
	verifier.now = func() time.Time { return now }

	claims, err := verifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL})
	if err != nil {
		t.Fatalf("expected signed token to verify: %v", err)
	}
	if claims.Sub != "repo:example/repo:ref" {
		t.Fatalf("unexpected subject %q", claims.Sub)
	}
}

func TestVerifyTokenRejectsForgedThreePartToken(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuer(t, key, "test-key")
	now := time.Unix(2000, 0)
	payload := fmt.Sprintf(`{"iss":%q,"aud":"uecb-broker","sub":"repo:example/repo:ref","exp":%d}`, issuer.URL, now.Add(time.Hour).Unix())
	token := fmt.Sprintf("header.%s.signature", base64.RawURLEncoding.EncodeToString([]byte(payload)))

	verifier := NewOIDCVerifier()
	verifier.now = func() time.Time { return now }

	if _, err := verifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL}); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected invalid token error for forged header, got %v", err)
	}
}

func TestVerifyTokenRejectsTamperedSignature(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuer(t, key, "test-key")
	now := time.Unix(2000, 0)
	token := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss: issuer.URL,
		Aud: "uecb-broker",
		Sub: "repo:example/repo:ref",
		Exp: now.Add(time.Hour).Unix(),
	})
	token += "tamper"

	verifier := NewOIDCVerifier()
	verifier.now = func() time.Time { return now }

	if _, err := verifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL}); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected invalid signature error, got %v", err)
	}
}

func TestVerifyTokenRejectsExpiredToken(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuer(t, key, "test-key")
	now := time.Unix(2000, 0)
	token := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss: issuer.URL,
		Aud: "uecb-broker",
		Sub: "repo:example/repo:ref",
		Exp: now.Add(-time.Second).Unix(),
	})

	verifier := NewOIDCVerifier()
	verifier.now = func() time.Time { return now }

	if _, err := verifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL}); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expected expired token error, got %v", err)
	}
}

func TestVerifyTokenValidatesClaimPayload(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuer(t, key, "test-key")
	verifier := NewOIDCVerifier()
	verifier.now = func() time.Time { return time.Unix(2000, 0) }

	for _, tc := range []struct {
		name     string
		fields   string
		audience string
		wantErr  error
	}{
		{"valid array and extension", `"aud":["other","broker"],"sub":"custom:subject","exp":3000,"nbf":1800,"iat":1900,"jti":"token-id","extension":{"value":true}`, "broker", nil},
		{"valid audience without configured match", `"aud":"other","sub":"custom:subject","exp":3000`, "", nil},
		{"missing audience", `"sub":"subject","exp":3000`, "", ErrInvalidAudience},
		{"empty audience array", `"aud":[],"sub":"subject","exp":3000`, "", ErrInvalidAudience},
		{"mixed audience array", `"aud":["broker",42],"sub":"subject","exp":3000`, "broker", ErrInvalidAudience},
		{"blank audience entry", `"aud":["broker"," "],"sub":"subject","exp":3000`, "broker", ErrInvalidAudience},
		{"missing subject", `"aud":"broker","exp":3000`, "broker", ErrInvalidSubject},
		{"blank subject", `"aud":"broker","sub":" ","exp":3000`, "broker", ErrInvalidToken},
		{"string expiration", `"aud":"broker","sub":"subject","exp":"3000"`, "broker", ErrInvalidToken},
		{"out of range expiration", `"aud":"broker","sub":"subject","exp":253402300800`, "broker", ErrInvalidToken},
		{"missing expiration", `"aud":"broker","sub":"subject"`, "broker", ErrTokenExpired},
		{"null not-before", `"aud":"broker","sub":"subject","exp":3000,"nbf":null`, "broker", ErrInvalidToken},
		{"negative not-before", `"aud":"broker","sub":"subject","exp":3000,"nbf":-1`, "broker", ErrInvalidToken},
		{"future not-before", `"aud":"broker","sub":"subject","exp":3000,"nbf":2001`, "broker", ErrTokenNotValidYet},
		{"empty validity window", `"aud":"broker","sub":"subject","exp":3000,"nbf":3000`, "broker", ErrInvalidToken},
		{"future issued-at", `"aud":"broker","sub":"subject","exp":3000,"iat":2001`, "broker", ErrTokenNotValidYet},
		{"duplicate claim", `"aud":"broker","sub":"subject","sub":"subject","exp":3000`, "broker", ErrInvalidToken},
		{"noncanonical claim name", `"aud":"broker","SUB":"subject","exp":3000`, "broker", ErrInvalidToken},
		{"invalid optional claim type", `"aud":"broker","sub":"subject","exp":3000,"actor":42`, "broker", ErrInvalidToken},
		{"control in optional claim", `"aud":"broker","sub":"subject","exp":3000,"repository":"owner/repo\n"`, "broker", ErrInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"iss":%q,%s}`, issuer.URL, tc.fields)
			token := signOIDCPayload(t, key, "test-key", []byte(payload))
			_, err := verifier.VerifyToken(context.Background(), token, tc.audience, []string{issuer.URL})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifyToken error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateOIDCClaims(t *testing.T) {
	claims := OIDCClaims{
		Iss: "https://token.actions.githubusercontent.com",
		Aud: "uecb-broker",
		Sub: "repo:example/repo:ref",
	}

	if err := ValidateOIDCClaims(claims, "uecb-broker", []string{"https://token.actions.githubusercontent.com"}); err != nil {
		t.Fatalf("expected claims to validate: %v", err)
	}

	if err := ValidateOIDCClaims(claims, "different", []string{"https://token.actions.githubusercontent.com"}); err != ErrInvalidAudience {
		t.Fatalf("expected invalid audience error, got %v", err)
	}
}

func TestOIDCClaimsEffectiveRepositoryAndOwner(t *testing.T) {
	claims := OIDCClaims{
		Sub:             "repo:acme/widgets:ref:refs/heads/main",
		Repository:      "acme/widgets",
		RepositoryOwner: "acme",
	}
	if claims.EffectiveRepository() != "acme/widgets" {
		t.Fatalf("unexpected repository %q", claims.EffectiveRepository())
	}
	if claims.EffectiveOwner() != "acme" {
		t.Fatalf("unexpected owner %q", claims.EffectiveOwner())
	}

	derived := OIDCClaims{Sub: "repo:acme/widgets:environment:prod"}
	if derived.EffectiveRepository() != "acme/widgets" {
		t.Fatalf("expected repo derived from sub, got %q", derived.EffectiveRepository())
	}
	if derived.EffectiveOwner() != "acme" {
		t.Fatalf("expected owner derived from sub, got %q", derived.EffectiveOwner())
	}
}

func TestAuthorizeOIDCPolicy(t *testing.T) {
	claims := OIDCClaims{
		Sub:             "repo:acme/widgets:ref:refs/heads/main",
		Repository:      "acme/widgets",
		RepositoryOwner: "acme",
	}

	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{}); err != nil {
		t.Fatalf("empty policy should allow: %v", err)
	}
	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{
		AllowedRepositories: []string{"acme/widgets"},
	}); err != nil {
		t.Fatalf("exact repository allowlist should allow: %v", err)
	}
	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{
		AllowedRepositories: []string{"acme/*"},
	}); err != nil {
		t.Fatalf("wildcard repository allowlist should allow: %v", err)
	}
	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{
		AllowedOwners: []string{"acme"},
	}); err != nil {
		t.Fatalf("owner allowlist should allow: %v", err)
	}
	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{
		AllowedRepositories: []string{"other/repo"},
		AllowedOwners:       []string{"other-org"},
	}); !errors.Is(err, ErrOIDCPolicyDenied) {
		t.Fatalf("expected policy denial, got %v", err)
	}
	// Union: owner match is enough even when repository list does not match.
	if err := AuthorizeOIDCPolicy(claims, model.OIDCPolicyConfig{
		AllowedRepositories: []string{"other/repo"},
		AllowedOwners:       []string{"acme"},
	}); err != nil {
		t.Fatalf("owner match should allow via union: %v", err)
	}
}

func TestOwnershipAllows(t *testing.T) {
	status := model.AllocationStatus{
		Subject:    "repo:acme/widgets:ref:refs/heads/main",
		Repository: "acme/widgets",
	}
	if !OwnershipAllows(OIDCClaims{Sub: status.Subject}, status) {
		t.Fatal("same subject should be allowed")
	}
	if OwnershipAllows(OIDCClaims{Sub: "repo:other/repo:ref:refs/heads/main", Repository: "other/repo"}, status) {
		t.Fatal("cross-tenant subject should be denied")
	}
	if !OwnershipAllows(OIDCClaims{Sub: "repo:acme/widgets:pull_request", Repository: "acme/widgets"}, status) {
		t.Fatal("same repository should be allowed as ownership fallback")
	}
	if !OwnershipAllows(OIDCClaims{Sub: "anyone"}, model.AllocationStatus{}) {
		t.Fatal("unbound allocation should allow any caller")
	}
	if OwnershipAllows(OIDCClaims{}, status) {
		t.Fatal("empty subject should not access bound allocation")
	}
}

func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newOIDCTestIssuer(t *testing.T, key *rsa.PrivateKey, kid string) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"jwks_uri": server.URL + "/.well-known/jwks",
		})
	})
	mux.HandleFunc("/.well-known/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksDocument{
			Keys: []jwkKey{{
				Kty: "RSA",
				Use: "sig",
				Kid: kid,
				Alg: "RS256",
				N:   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				E:   base64.RawURLEncoding.EncodeToString(bigEndianInt(key.E)),
			}},
		})
	})

	return server
}

func signedOIDCToken(t *testing.T, key *rsa.PrivateKey, kid string, claims OIDCClaims) string {
	t.Helper()

	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return signOIDCPayload(t, key, kid, claimsBytes)
}

func signOIDCPayload(t *testing.T, key *rsa.PrivateKey, kid string, claimsBytes []byte) string {
	t.Helper()

	headerBytes, err := json.Marshal(jwtHeader{Alg: "RS256", Kid: kid, Typ: "JWT"})
	if err != nil {
		t.Fatal(err)
	}

	header := base64.RawURLEncoding.EncodeToString(headerBytes)
	payload := base64.RawURLEncoding.EncodeToString(claimsBytes)
	signingInput := []byte(header + "." + payload)
	digest := sha256.Sum256(signingInput)
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}

	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func bigEndianInt(value int) []byte {
	if value == 0 {
		return []byte{0}
	}
	var encoded []byte
	for value > 0 {
		encoded = append([]byte{byte(value)}, encoded...)
		value >>= 8
	}
	return encoded
}

func TestAuthorizeOIDCPolicyActors(t *testing.T) {
	policy := model.OIDCPolicyConfig{AllowedRepositories: []string{"owner/home"}, AllowedActors: []string{"Owner", "renovate[bot]"}}
	for _, tc := range []struct {
		repo, actor string
		ok          bool
	}{
		{"owner/home", "owner", true},
		{"owner/home", "renovate[bot]", true},
		{"owner/home", "collaborator", false},
		{"owner/home", "", false},
		{"owner/other", "owner", false},
	} {
		err := AuthorizeOIDCPolicy(OIDCClaims{Sub: "repo:" + tc.repo + ":ref:refs/heads/main", Repository: tc.repo, Actor: tc.actor}, policy)
		if (err == nil) != tc.ok {
			t.Errorf("%s by %q: err=%v want ok=%v", tc.repo, tc.actor, err, tc.ok)
		}
	}
	// Actors alone also restrict an otherwise open policy.
	if err := AuthorizeOIDCPolicy(OIDCClaims{Sub: "x", Actor: "stranger"}, model.OIDCPolicyConfig{AllowedActors: []string{"owner"}}); err == nil {
		t.Error("an unlisted actor must be denied")
	}
}

func TestVerifyTokenGitHubRS256Fixture(t *testing.T) {
	key := mustRSAKey(t)
	issuer := newOIDCTestIssuerWithAlg(t, key, "gh-key-2026", "RS256")
	now := time.Unix(2000, 0)
	token := signedOIDCTokenWithAlg(t, key, "gh-key-2026", JWTAlgRS256, OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:acme/widgets:ref:refs/heads/main",
		Exp:             now.Add(10 * time.Minute).Unix(),
		Nbf:             now.Add(-time.Minute).Unix(),
		Iat:             now.Add(-time.Minute).Unix(),
		Jti:             "gh-oidc-jti-1",
		Repository:      "acme/widgets",
		RepositoryOwner: "acme",
		WorkflowRef:     "acme/widgets/.github/workflows/ci.yml@refs/heads/main",
		Actor:           "octocat",
		Ref:             "refs/heads/main",
		EventName:       "push",
		RunAttempt:      "1",
	})

	// Default verifier (no explicit per-issuer config) keeps RS256 working for GitHub OIDC.
	defaultVerifier := NewOIDCVerifier()
	defaultVerifier.now = func() time.Time { return now }
	claims, err := defaultVerifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL})
	if err != nil {
		t.Fatalf("expected GitHub RS256 token to verify with default verifier: %v", err)
	}
	if claims.Repository != "acme/widgets" || claims.Actor != "octocat" {
		t.Fatalf("unexpected GitHub claims: %+v", claims)
	}

	// Explicit per-issuer RS256 allowlist also verifies GitHub RS256 tokens.
	explicitVerifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{{
		Issuer:            issuer.URL,
		AllowedAlgorithms: []string{"RS256"},
	}})
	if err != nil {
		t.Fatalf("NewOIDCVerifierWithIssuers: %v", err)
	}
	explicitVerifier.now = func() time.Time { return now }
	if _, err := explicitVerifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL}); err != nil {
		t.Fatalf("expected GitHub RS256 token to verify with explicit RS256 allowlist: %v", err)
	}
}

func TestVerifyTokenOptInRSAPSSPerIssuer(t *testing.T) {
	now := time.Unix(2000, 0)
	for _, alg := range []JWTAlgorithm{JWTAlgPS256, JWTAlgPS384, JWTAlgPS512} {
		t.Run(string(alg), func(t *testing.T) {
			key := mustRSAKey(t)
			issuer := newOIDCTestIssuerWithAlg(t, key, "pss-key-1", string(alg))
			token := signedOIDCTokenWithAlg(t, key, "pss-key-1", alg, OIDCClaims{
				Iss: issuer.URL,
				Aud: "uecb-broker",
				Sub: "repo:acme/widgets:ref:refs/heads/main",
				Exp: now.Add(time.Hour).Unix(),
				Nbf: now.Add(-time.Minute).Unix(),
			})

			verifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{{
				Issuer:            issuer.URL,
				AllowedAlgorithms: []string{string(alg)},
			}})
			if err != nil {
				t.Fatalf("NewOIDCVerifierWithIssuers: %v", err)
			}
			verifier.now = func() time.Time { return now }

			claims, err := verifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL})
			if err != nil {
				t.Fatalf("expected %s token to verify when allowlisted: %v", alg, err)
			}
			if claims.Sub != "repo:acme/widgets:ref:refs/heads/main" {
				t.Fatalf("unexpected subject %q", claims.Sub)
			}

			// Default verifier (RS256-only) must reject opt-in PSS tokens.
			defaultVerifier := NewOIDCVerifier()
			defaultVerifier.now = func() time.Time { return now }
			if _, err := defaultVerifier.VerifyToken(context.Background(), token, "uecb-broker", []string{issuer.URL}); !errors.Is(err, ErrUnsupportedAlgorithm) {
				t.Fatalf("expected ErrUnsupportedAlgorithm for %s on default RS256-only issuer, got %v", alg, err)
			}
		})
	}
}

func TestVerifyTokenRejectsDisallowedAndConfusedAlgorithms(t *testing.T) {
	key := mustRSAKey(t)
	ghIssuer := newOIDCTestIssuerWithAlg(t, key, "gh-key", "RS256")
	pssIssuer := newOIDCTestIssuerWithAlg(t, key, "pss-key", "PS256")
	now := time.Unix(2000, 0)

	verifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{
		{Issuer: ghIssuer.URL, AllowedAlgorithms: []string{"RS256"}},
		{Issuer: pssIssuer.URL, AllowedAlgorithms: []string{"PS256"}},
	})
	if err != nil {
		t.Fatalf("NewOIDCVerifierWithIssuers: %v", err)
	}
	verifier.now = func() time.Time { return now }
	allowedIssuers := []string{ghIssuer.URL, pssIssuer.URL}

	claimsFor := func(iss string) []byte {
		b, err := json.Marshal(OIDCClaims{
			Iss: iss,
			Aud: "uecb-broker",
			Sub: "repo:acme/widgets:ref:refs/heads/main",
			Exp: now.Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("alg none rejected", func(t *testing.T) {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"gh-key","typ":"JWT"}`))
		pay := base64.RawURLEncoding.EncodeToString(claimsFor(ghIssuer.URL))
		tok := hdr + "." + pay + "."
		if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowedIssuers); !errors.Is(err, ErrUnsupportedAlgorithm) {
			t.Fatalf("expected ErrUnsupportedAlgorithm for alg=none, got %v", err)
		}
	})

	for _, hsAlg := range []string{"HS256", "HS384", "HS512"} {
		t.Run("alg "+hsAlg+" key confusion rejected", func(t *testing.T) {
			hdr := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"alg":%q,"kid":"gh-key","typ":"JWT"}`, hsAlg)))
			pay := base64.RawURLEncoding.EncodeToString(claimsFor(ghIssuer.URL))
			signingInput := hdr + "." + pay
			// Simulate HMAC-with-RSA-public-key confusion attack.
			mac := hmac.New(sha256.New, key.N.Bytes())
			_, _ = mac.Write([]byte(signingInput))
			sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
			tok := signingInput + "." + sig
			if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowedIssuers); !errors.Is(err, ErrUnsupportedAlgorithm) {
				t.Fatalf("expected ErrUnsupportedAlgorithm for %s, got %v", hsAlg, err)
			}
		})
	}

	t.Run("PS256 rejected for RS256-only issuer", func(t *testing.T) {
		tok := signedOIDCTokenWithAlg(t, key, "gh-key", JWTAlgPS256, OIDCClaims{
			Iss: ghIssuer.URL,
			Aud: "uecb-broker",
			Sub: "repo:acme/widgets:ref:refs/heads/main",
			Exp: now.Add(time.Hour).Unix(),
		})
		if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowedIssuers); !errors.Is(err, ErrUnsupportedAlgorithm) {
			t.Fatalf("expected ErrUnsupportedAlgorithm for PS256 on RS256-only issuer, got %v", err)
		}
	})

	t.Run("RS256 rejected for PS256-only issuer", func(t *testing.T) {
		tok := signedOIDCTokenWithAlg(t, key, "pss-key", JWTAlgRS256, OIDCClaims{
			Iss: pssIssuer.URL,
			Aud: "uecb-broker",
			Sub: "repo:acme/widgets:ref:refs/heads/main",
			Exp: now.Add(time.Hour).Unix(),
		})
		if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowedIssuers); !errors.Is(err, ErrUnsupportedAlgorithm) {
			t.Fatalf("expected ErrUnsupportedAlgorithm for RS256 on PS256-only issuer, got %v", err)
		}
	})

	t.Run("PKCS1v15 signature rejected when header claims PS256", func(t *testing.T) {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"PS256","kid":"pss-key","typ":"JWT"}`))
		pay := base64.RawURLEncoding.EncodeToString(claimsFor(pssIssuer.URL))
		signingInput := []byte(hdr + "." + pay)
		digest := sha256.Sum256(signingInput)
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		tok := hdr + "." + pay + "." + base64.RawURLEncoding.EncodeToString(sig)
		if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowedIssuers); !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("expected ErrInvalidSignature for PKCS1v15 sig under PS256 header, got %v", err)
		}
	})
}

func TestVerifyTokenPinsKeysToIssuerJWKS(t *testing.T) {
	now := time.Unix(2000, 0)
	keyA := mustRSAKey(t)
	keyB := mustRSAKey(t)
	issuerA := newOIDCTestIssuerWithAlg(t, keyA, "shared-kid", "RS256")
	issuerB := newOIDCTestIssuerWithAlg(t, keyB, "shared-kid", "RS256")

	verifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{
		{Issuer: issuerA.URL, AllowedAlgorithms: []string{"RS256"}},
		{Issuer: issuerB.URL, AllowedAlgorithms: []string{"RS256"}},
	})
	if err != nil {
		t.Fatalf("NewOIDCVerifierWithIssuers: %v", err)
	}
	verifier.now = func() time.Time { return now }
	allowed := []string{issuerA.URL, issuerB.URL}

	// Warm issuer B's JWKS cache first.
	tokB := signedOIDCTokenWithAlg(t, keyB, "shared-kid", JWTAlgRS256, OIDCClaims{
		Iss: issuerB.URL,
		Aud: "uecb-broker",
		Sub: "repo:acme/widgets:ref:refs/heads/main",
		Exp: now.Add(time.Hour).Unix(),
	})
	if _, err := verifier.VerifyToken(context.Background(), tokB, "uecb-broker", allowed); err != nil {
		t.Fatalf("expected issuer B token to verify: %v", err)
	}

	// Token claiming issuer A but signed with issuer B's key must fail (pinned to issuer A's JWKS).
	crossIssuerTok := signedOIDCTokenWithAlg(t, keyB, "shared-kid", JWTAlgRS256, OIDCClaims{
		Iss: issuerA.URL,
		Aud: "uecb-broker",
		Sub: "repo:acme/widgets:ref:refs/heads/main",
		Exp: now.Add(time.Hour).Unix(),
	})
	if _, err := verifier.VerifyToken(context.Background(), crossIssuerTok, "uecb-broker", allowed); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for cross-issuer key, got %v", err)
	}

	// Token with unknown kid not in issuer A's JWKS must fail.
	unknownKidTok := signedOIDCTokenWithAlg(t, keyA, "not-in-jwks", JWTAlgRS256, OIDCClaims{
		Iss: issuerA.URL,
		Aud: "uecb-broker",
		Sub: "repo:acme/widgets:ref:refs/heads/main",
		Exp: now.Add(time.Hour).Unix(),
	})
	if _, err := verifier.VerifyToken(context.Background(), unknownKidTok, "uecb-broker", allowed); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for unknown kid, got %v", err)
	}

	// Token attempting key injection via embedded header fields must fail.
	for _, field := range []string{"jwk", "jku", "x5u", "x5c"} {
		t.Run("rejects embedded "+field, func(t *testing.T) {
			hdrJSON := fmt.Sprintf(`{"alg":"RS256","kid":"shared-kid",%q:"https://attacker.example/jwks"}`, field)
			hdr := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
			payBytes, _ := json.Marshal(OIDCClaims{
				Iss: issuerA.URL,
				Aud: "uecb-broker",
				Sub: "repo:acme/widgets:ref:refs/heads/main",
				Exp: now.Add(time.Hour).Unix(),
			})
			pay := base64.RawURLEncoding.EncodeToString(payBytes)
			signingInput := []byte(hdr + "." + pay)
			digest := sha256.Sum256(signingInput)
			sig, err := rsa.SignPKCS1v15(rand.Reader, keyA, crypto.SHA256, digest[:])
			if err != nil {
				t.Fatal(err)
			}
			tok := hdr + "." + pay + "." + base64.RawURLEncoding.EncodeToString(sig)
			if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowed); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("expected ErrInvalidToken for embedded %s header, got %v", field, err)
			}
		})
	}

	// Explicit pinned JWKSURI bypasses discovery and pins directly to the configured JWKS endpoint.
	t.Run("explicit pinned jwksURI", func(t *testing.T) {
		keyC := mustRSAKey(t)
		discoveryCalled := false
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
			discoveryCalled = true
			http.Error(w, "discovery should not be called", http.StatusInternalServerError)
		})
		mux.HandleFunc("/pinned-jwks", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(jwksDocument{
				Keys: []jwkKey{{
					Kty: "RSA",
					Use: "sig",
					Kid: "pinned-kid",
					Alg: "PS256",
					N:   base64.RawURLEncoding.EncodeToString(keyC.N.Bytes()),
					E:   base64.RawURLEncoding.EncodeToString(bigEndianInt(keyC.E)),
				}},
			})
		})
		pinnedVerifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{{
			Issuer:            srv.URL,
			AllowedAlgorithms: []string{"PS256"},
			JWKSURI:           srv.URL + "/pinned-jwks",
		}})
		if err != nil {
			t.Fatal(err)
		}
		pinnedVerifier.now = func() time.Time { return now }
		tok := signedOIDCTokenWithAlg(t, keyC, "pinned-kid", JWTAlgPS256, OIDCClaims{
			Iss: srv.URL,
			Aud: "uecb-broker",
			Sub: "repo:acme/widgets:ref:refs/heads/main",
			Exp: now.Add(time.Hour).Unix(),
		})
		if _, err := pinnedVerifier.VerifyToken(context.Background(), tok, "uecb-broker", []string{srv.URL}); err != nil {
			t.Fatalf("expected pinned JWKS token to verify: %v", err)
		}
		if discoveryCalled {
			t.Fatal("expected explicit jwksURI to bypass discovery")
		}
	})
}

func newOIDCTestIssuerWithAlg(t *testing.T, key *rsa.PrivateKey, kid, alg string) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   server.URL,
			"jwks_uri": server.URL + "/.well-known/jwks",
		})
	})
	mux.HandleFunc("/.well-known/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksDocument{
			Keys: []jwkKey{{
				Kty: "RSA",
				Use: "sig",
				Kid: kid,
				Alg: alg,
				N:   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				E:   base64.RawURLEncoding.EncodeToString(bigEndianInt(key.E)),
			}},
		})
	})

	return server
}

func signedOIDCTokenWithAlg(t *testing.T, key *rsa.PrivateKey, kid string, alg JWTAlgorithm, claims OIDCClaims) string {
	t.Helper()

	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	headerBytes, err := json.Marshal(jwtHeader{Alg: string(alg), Kid: kid, Typ: "JWT"})
	if err != nil {
		t.Fatal(err)
	}

	header := base64.RawURLEncoding.EncodeToString(headerBytes)
	payload := base64.RawURLEncoding.EncodeToString(claimsBytes)
	signingInput := []byte(header + "." + payload)

	var signature []byte
	switch alg {
	case JWTAlgRS256:
		digest := sha256.Sum256(signingInput)
		signature, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	case JWTAlgPS256:
		digest := sha256.Sum256(signingInput)
		signature, err = rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA256,
		})
	case JWTAlgPS384:
		digest := sha512.Sum384(signingInput)
		signature, err = rsa.SignPSS(rand.Reader, key, crypto.SHA384, digest[:], &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA384,
		})
	case JWTAlgPS512:
		digest := sha512.Sum512(signingInput)
		signature, err = rsa.SignPSS(rand.Reader, key, crypto.SHA512, digest[:], &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA512,
		})
	default:
		t.Fatalf("unsupported test signing algorithm %q", alg)
	}
	if err != nil {
		t.Fatal(err)
	}

	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(signature)
}
