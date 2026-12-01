package gcpcloudbuild

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const googleWorkerIssuer = "https://accounts.google.com"
const googleWorkerJWKS = "https://www.googleapis.com/oauth2/v3/certs"

var numericSubject = regexp.MustCompile(`^[1-9][0-9]{0,39}$`)

// A Google service-account ID token authenticates the account, not a build.
// This independent control-plane resolver must attest that the account is
// dedicated to exactly one executing build and cannot be minted or used by
// another build or workload. There is no production resolver in this slice.
type exclusiveWorkerIdentity interface {
	ResolveExclusiveBuildPrincipal(ctx context.Context, subject, audience string) (workerEvidence, error)
}

type googleWorkerVerifier struct {
	keys      *http.Client
	exclusive exclusiveWorkerIdentity
	now       func() time.Time
}

func newGoogleWorkerVerifier(transport http.RoundTripper, exclusive exclusiveWorkerIdentity, now func() time.Time) (*googleWorkerVerifier, error) {
	if exclusive == nil || now == nil {
		return nil, ErrUnverified
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &googleWorkerVerifier{
		keys: &http.Client{Transport: transport, Timeout: 4 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		exclusive: exclusive, now: now,
	}, nil
}

type googleTokenClaims struct {
	Issuer        string `json:"iss"`
	Audience      string `json:"aud"`
	Subject       string `json:"sub"`
	Authorized    string `json:"azp"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Issued        int64  `json:"iat"`
	Expires       int64  `json:"exp"`
}

func (v *googleWorkerVerifier) VerifyExecutingBuild(ctx context.Context, token, audience string) (workerEvidence, error) {
	parts := strings.Split(token, ".")
	if !strings.HasPrefix(audience, pilotAudience+"/") || len(token) > 16384 || len(parts) != 3 {
		return workerEvidence{}, ErrUnverified
	}
	decode := base64.RawURLEncoding.Strict().DecodeString
	headerRaw, eHeader := decode(parts[0])
	bodyRaw, eBody := decode(parts[1])
	sig, eSig := decode(parts[2])
	var header struct {
		Algorithm string `json:"alg"`
		ID        string `json:"kid"`
	}
	var claims googleTokenClaims
	if eHeader != nil || eBody != nil || eSig != nil ||
		json.Unmarshal(headerRaw, &header) != nil || json.Unmarshal(bodyRaw, &claims) != nil ||
		header.Algorithm != "RS256" || len(header.ID) == 0 || len(header.ID) > 128 ||
		claims.Issuer != googleWorkerIssuer || claims.Audience != audience ||
		!numericSubject.MatchString(claims.Subject) || claims.Authorized != claims.Subject ||
		!claims.EmailVerified || !strings.HasSuffix(claims.Email, ".iam.gserviceaccount.com") ||
		claims.Issued <= 0 || claims.Expires <= claims.Issued {
		return workerEvidence{}, ErrUnverified
	}
	issued, expires := time.Unix(claims.Issued, 0), time.Unix(claims.Expires, 0)
	now := v.now()
	if now.Before(issued) || now.Sub(issued) > time.Minute || !now.Before(expires) {
		return workerEvidence{}, ErrUnverified
	}
	key, err := v.key(ctx, header.ID)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return workerEvidence{}, ErrUnverified
	}
	evidence, err := v.exclusive.ResolveExclusiveBuildPrincipal(ctx, claims.Subject, audience)
	if err != nil || evidence.WorkerIdentity != claims.Email || evidence.WorkerSubject != claims.Subject ||
		evidence.Audience != audience || evidence.Expires.IsZero() || !v.now().Before(evidence.Expires) {
		return workerEvidence{}, ErrUnverified
	}
	if evidence.Expires.After(expires) {
		evidence.Expires = expires
	}
	evidence.Issued = issued
	return evidence, nil
}

func (v *googleWorkerVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googleWorkerJWKS, nil)
	if err != nil {
		return nil, ErrUnverified
	}
	resp, err := v.keys.Do(req)
	if err != nil {
		return nil, ErrUnverified
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrUnverified
	}
	const max = 64 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	var keys struct {
		Keys []struct {
			ID       string `json:"kid"`
			Type     string `json:"kty"`
			Use      string `json:"use"`
			Alg      string `json:"alg"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if err != nil || len(body) > max || json.Unmarshal(body, &keys) != nil {
		return nil, ErrUnverified
	}
	var selected *rsa.PublicKey
	for _, k := range keys.Keys {
		if k.ID != kid {
			continue
		}
		n, errN := base64.RawURLEncoding.Strict().DecodeString(k.Modulus)
		e, errE := base64.RawURLEncoding.Strict().DecodeString(k.Exponent)
		if selected != nil || k.Type != "RSA" || k.Use != "sig" || k.Alg != "RS256" || errN != nil ||
			errE != nil || len(n) > 1024 || len(e) == 0 || len(e) > 4 {
			return nil, ErrUnverified
		}
		modulus := new(big.Int).SetBytes(n)
		exp := new(big.Int).SetBytes(e)
		if modulus.BitLen() < 2048 || !exp.IsInt64() || exp.Int64() < 3 || exp.Int64() > 2147483647 ||
			exp.Bit(0) != 1 {
			return nil, ErrUnverified
		}
		selected = &rsa.PublicKey{N: modulus, E: int(exp.Int64())}
	}
	if selected == nil {
		return nil, ErrUnverified
	}
	return selected, nil
}
