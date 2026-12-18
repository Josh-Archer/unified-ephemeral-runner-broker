package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// newCountingJWKSIssuer serves discovery and a one-key JWKS and counts JWKS fetches.
func newCountingJWKSIssuer(t *testing.T, kid string, pub jwkKey) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var jwksHits atomic.Int64
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: srv.URL, JWKSURI: srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		jwksHits.Add(1)
		pub.Kid = kid
		_ = json.NewEncoder(w).Encode(jwksDocument{Keys: []jwkKey{pub}})
	})
	return srv, &jwksHits
}

func TestForgedTokensDoNotBypassJWKSCacheEveryRequest(t *testing.T) {
	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	pub := jwkKey{
		Kty: "RSA", Use: "sig", Alg: "RS256",
		N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		E: base64.RawURLEncoding.EncodeToString(bigEndianInt(key.E)),
	}
	srv, hits := newCountingJWKSIssuer(t, "real-kid", pub)
	verifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{{Issuer: srv.URL, AllowedAlgorithms: []string{"RS256"}}})
	if err != nil {
		t.Fatal(err)
	}
	verifier.now = func() time.Time { return now }
	allowed := []string{srv.URL}
	claims := OIDCClaims{Iss: srv.URL, Aud: "uecb-broker", Sub: "repo:acme/widgets:ref:refs/heads/main", Exp: now.Add(time.Hour).Unix()}

	// Warm the cache with a genuine token.
	good := signedOIDCTokenWithAlg(t, key, "real-kid", JWTAlgRS256, claims)
	if _, err := verifier.VerifyToken(context.Background(), good, "uecb-broker", allowed); err != nil {
		t.Fatalf("genuine token rejected: %v", err)
	}
	warm := hits.Load()

	// Claims are unsigned, so anyone can mint tokens with the right iss/aud/exp.
	other := mustRSAKey(t)
	const forged = 25
	for i := 0; i < forged; i++ {
		kid := "real-kid" // bad signature on a known kid
		if i%2 == 1 {
			kid = "random-kid-" + string(rune('a'+i)) // unknown kid
		}
		tok := signedOIDCTokenWithAlg(t, other, kid, JWTAlgRS256, claims)
		if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", allowed); err == nil {
			t.Fatal("forged token accepted")
		}
	}
	if extra := hits.Load() - warm; extra > 1 {
		t.Fatalf("%d forged tokens caused %d JWKS fetches; forced refreshes must be rate limited", forged, extra)
	}

	// A genuine rotation still works once the cooldown has passed.
	later := now.Add(jwksForcedRefreshCooldown + time.Second)
	verifier.now = func() time.Time { return later }
	claims.Exp = later.Add(time.Hour).Unix()
	rotated := signedOIDCTokenWithAlg(t, key, "real-kid", JWTAlgRS256, claims)
	if _, err := verifier.VerifyToken(context.Background(), rotated, "uecb-broker", allowed); err != nil {
		t.Fatalf("genuine token rejected after cooldown: %v", err)
	}
}

func TestOversizedJWKSDocumentIsRejected(t *testing.T) {
	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(discoveryDocument{Issuer: srv.URL, JWKSURI: srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []jwkKey{{
				Kty: "RSA", Use: "sig", Alg: "RS256", Kid: "real-kid",
				N: base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				E: base64.RawURLEncoding.EncodeToString(bigEndianInt(key.E)),
			}},
			"padding": strings.Repeat("A", maxOIDCDocumentBytes+1024),
		})
	})
	verifier, err := NewOIDCVerifierWithIssuers([]model.OIDCIssuerConfig{{Issuer: srv.URL, AllowedAlgorithms: []string{"RS256"}}})
	if err != nil {
		t.Fatal(err)
	}
	verifier.now = func() time.Time { return now }
	tok := signedOIDCTokenWithAlg(t, key, "real-kid", JWTAlgRS256, OIDCClaims{
		Iss: srv.URL, Aud: "uecb-broker", Sub: "repo:acme/widgets:ref:refs/heads/main", Exp: now.Add(time.Hour).Unix(),
	})
	if _, err := verifier.VerifyToken(context.Background(), tok, "uecb-broker", []string{srv.URL}); err == nil {
		t.Fatal("token verified against a JWKS document larger than the size limit")
	}
}
