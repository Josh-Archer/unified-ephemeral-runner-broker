package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/httpx"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	oidcCacheTTL = time.Hour
	// jwksForcedRefreshCooldown bounds how often unknown-kid or bad-signature
	// tokens may bypass the JWKS cache for one issuer. Claims are unsigned, so
	// without a bound any caller can turn requests into issuer fetches.
	jwksForcedRefreshCooldown = 30 * time.Second
	oidcFetchTimeout          = 10 * time.Second
	maxOIDCDocumentBytes      = 1 << 20
	maxOIDCTimestamp          = 253402300799 // 9999-12-31T23:59:59Z
)

var (
	ErrMissingBearerToken   = errors.New("missing bearer token")
	ErrInvalidBearerToken   = errors.New("invalid bearer token")
	ErrInvalidAudience      = errors.New("invalid oidc audience")
	ErrInvalidIssuer        = errors.New("invalid oidc issuer")
	ErrInvalidSubject       = errors.New("missing oidc subject")
	ErrInvalidToken         = errors.New("invalid oidc token")
	ErrUnsupportedAlgorithm = errors.New("unsupported oidc token algorithm")
	ErrInvalidSignature     = errors.New("invalid oidc token signature")
	ErrTokenExpired         = errors.New("expired oidc token")
	ErrTokenNotValidYet     = errors.New("oidc token not valid yet")
	ErrOIDCPolicyDenied     = errors.New("oidc identity is not allowed by policy")
	ErrAllocationForbidden  = errors.New("allocation access forbidden")
)

// OIDCClaims holds verified GitHub Actions OIDC identity claims used for
// authentication, allowlist authorization, and allocation ownership binding.
type OIDCClaims struct {
	Iss             string      `json:"iss"`
	Aud             interface{} `json:"aud"`
	Sub             string      `json:"sub"`
	Exp             int64       `json:"exp"`
	Nbf             int64       `json:"nbf,omitempty"`
	Iat             int64       `json:"iat,omitempty"`
	Jti             string      `json:"jti,omitempty"`
	Repository      string      `json:"repository,omitempty"`
	RepositoryOwner string      `json:"repository_owner,omitempty"`
	WorkflowRef     string      `json:"workflow_ref,omitempty"`
	JobWorkflowRef  string      `json:"job_workflow_ref,omitempty"`
	Actor           string      `json:"actor,omitempty"`
	Ref             string      `json:"ref,omitempty"`
	SHA             string      `json:"sha,omitempty"`
	EventName       string      `json:"event_name,omitempty"`
	RunAttempt      string      `json:"run_attempt,omitempty"`
}

// EffectiveRepository returns the repository claim, or derives owner/repo from sub.
func (c OIDCClaims) EffectiveRepository() string {
	if repo := strings.TrimSpace(c.Repository); repo != "" {
		return repo
	}
	// GitHub Actions sub formats: repo:OWNER/REPO:ref:..., repo:OWNER/REPO:environment:..., etc.
	if !strings.HasPrefix(c.Sub, "repo:") {
		return ""
	}
	rest := strings.TrimPrefix(c.Sub, "repo:")
	parts := strings.SplitN(rest, ":", 2)
	if len(parts) == 0 {
		return ""
	}
	if strings.Contains(parts[0], "/") {
		return parts[0]
	}
	return ""
}

// EffectiveOwner returns the repository owner claim, or derives it from repository/sub.
func (c OIDCClaims) EffectiveOwner() string {
	if owner := strings.TrimSpace(c.RepositoryOwner); owner != "" {
		return owner
	}
	repo := c.EffectiveRepository()
	if i := strings.Index(repo, "/"); i > 0 {
		return repo[:i]
	}
	return ""
}

// JWTAlgorithm identifies a supported asymmetric JWT signature algorithm.
type JWTAlgorithm string

const (
	JWTAlgRS256 JWTAlgorithm = "RS256"
	JWTAlgPS256 JWTAlgorithm = "PS256"
	JWTAlgPS384 JWTAlgorithm = "PS384"
	JWTAlgPS512 JWTAlgorithm = "PS512"

	minRSAKeyBits = 2048
)

// ParseJWTAlgorithm validates that alg is a supported asymmetric RSA JWT
// signing algorithm. Symmetric algorithms (HS*) and "none" are always rejected.
func ParseJWTAlgorithm(alg string) (JWTAlgorithm, error) {
	switch JWTAlgorithm(alg) {
	case JWTAlgRS256, JWTAlgPS256, JWTAlgPS384, JWTAlgPS512:
		return JWTAlgorithm(alg), nil
	default:
		return "", fmt.Errorf("%w: %w: %q", ErrInvalidToken, ErrUnsupportedAlgorithm, alg)
	}
}

type issuerPolicy struct {
	allowedAlgs map[JWTAlgorithm]struct{}
	jwksURI     string
}

type OIDCVerifier struct {
	client *http.Client
	now    func() time.Time

	mu        sync.Mutex
	discovery map[string]cachedDiscovery
	keys      map[string]cachedJWKS
	issuers   map[string]issuerPolicy
	// lastForcedRefresh records the last cache-bypassing JWKS fetch per issuer.
	lastForcedRefresh map[string]time.Time
}

type cachedDiscovery struct {
	jwksURI string
	expires time.Time
}

type cachedJWKS struct {
	jwksURI string
	keys    []jwkKey
	expires time.Time
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ,omitempty"`
}

type discoveryDocument struct {
	Issuer  string `json:"issuer,omitempty"`
	JWKSURI string `json:"jwks_uri"`
}

type jwksDocument struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use,omitempty"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func NewOIDCVerifier() *OIDCVerifier {
	return &OIDCVerifier{
		client:            httpx.New(httpx.Options{Timeout: oidcFetchTimeout}),
		now:               time.Now,
		discovery:         make(map[string]cachedDiscovery),
		keys:              make(map[string]cachedJWKS),
		issuers:           make(map[string]issuerPolicy),
		lastForcedRefresh: make(map[string]time.Time),
	}
}

// NewOIDCVerifierWithIssuers constructs an OIDCVerifier with explicit per-issuer
// algorithm allowlists and optional pinned JWKS URIs.
func NewOIDCVerifierWithIssuers(issuers []model.OIDCIssuerConfig) (*OIDCVerifier, error) {
	v := NewOIDCVerifier()
	if err := v.ConfigureIssuers(issuers); err != nil {
		return nil, err
	}
	return v, nil
}

// ConfigureIssuers replaces the verifier's per-issuer algorithm allowlists and
// optional pinned JWKS URIs.
func (v *OIDCVerifier) ConfigureIssuers(issuers []model.OIDCIssuerConfig) error {
	policies, err := buildIssuerPolicies(issuers)
	if err != nil {
		return err
	}
	v.mu.Lock()
	v.issuers = policies
	v.mu.Unlock()
	return nil
}

func buildIssuerPolicies(issuers []model.OIDCIssuerConfig) (map[string]issuerPolicy, error) {
	policies := make(map[string]issuerPolicy, len(issuers))
	for _, cfg := range issuers {
		issuer := strings.TrimSpace(cfg.Issuer)
		if issuer == "" {
			return nil, fmt.Errorf("%w: empty issuer", ErrInvalidIssuer)
		}
		if _, exists := policies[issuer]; exists {
			return nil, fmt.Errorf("%w: duplicate issuer %q", ErrInvalidIssuer, issuer)
		}
		if len(cfg.AllowedAlgorithms) == 0 {
			return nil, fmt.Errorf("%w: %w: issuer %q has empty algorithm allowlist", ErrInvalidToken, ErrUnsupportedAlgorithm, issuer)
		}
		allowed := make(map[JWTAlgorithm]struct{}, len(cfg.AllowedAlgorithms))
		for _, rawAlg := range cfg.AllowedAlgorithms {
			alg, err := ParseJWTAlgorithm(rawAlg)
			if err != nil {
				return nil, fmt.Errorf("issuer %q: %w", issuer, err)
			}
			allowed[alg] = struct{}{}
		}
		policies[issuer] = issuerPolicy{
			allowedAlgs: allowed,
			jwksURI:     strings.TrimSpace(cfg.JWKSURI),
		}
	}
	return policies, nil
}

func (v *OIDCVerifier) VerifyToken(ctx context.Context, rawToken string, expectedAudience string, allowedIssuers []string) (OIDCClaims, error) {
	v.mu.Lock()
	configured := make(map[string]issuerPolicy, len(v.issuers))
	for k, p := range v.issuers {
		configured[k] = p
	}
	v.mu.Unlock()

	policies := make(map[string]issuerPolicy, len(allowedIssuers))
	for _, issuer := range allowedIssuers {
		if p, ok := configured[issuer]; ok {
			policies[issuer] = p
			continue
		}
		// Default allowlist for callers that do not pass explicit per-issuer
		// config (e.g. GitHub Actions OIDC): RS256 only.
		policies[issuer] = issuerPolicy{
			allowedAlgs: map[JWTAlgorithm]struct{}{JWTAlgRS256: {}},
		}
	}
	return v.verifyTokenWithPolicies(ctx, rawToken, expectedAudience, allowedIssuers, policies)
}

// VerifyTokenWithIssuers verifies rawToken against an explicit list of per-issuer
// configurations, each with its own algorithm allowlist and optional pinned JWKS URI.
func (v *OIDCVerifier) VerifyTokenWithIssuers(ctx context.Context, rawToken string, expectedAudience string, issuers []model.OIDCIssuerConfig) (OIDCClaims, error) {
	policies, err := buildIssuerPolicies(issuers)
	if err != nil {
		return OIDCClaims{}, err
	}
	allowedIssuers := make([]string, 0, len(issuers))
	for _, cfg := range issuers {
		allowedIssuers = append(allowedIssuers, strings.TrimSpace(cfg.Issuer))
	}
	return v.verifyTokenWithPolicies(ctx, rawToken, expectedAudience, allowedIssuers, policies)
}

func (v *OIDCVerifier) verifyTokenWithPolicies(
	ctx context.Context,
	rawToken string,
	expectedAudience string,
	allowedIssuers []string,
	policies map[string]issuerPolicy,
) (OIDCClaims, error) {
	header, claims, signingInput, signature, err := parseJWT(rawToken)
	if err != nil {
		return OIDCClaims{}, err
	}
	alg, err := ParseJWTAlgorithm(header.Alg)
	if err != nil {
		return OIDCClaims{}, err
	}
	if !validOIDCClaimString(header.Kid) {
		return OIDCClaims{}, ErrInvalidToken
	}
	if err := ValidateOIDCClaims(claims, expectedAudience, allowedIssuers); err != nil {
		return OIDCClaims{}, err
	}
	if err := validateOIDCTimeClaims(claims, v.now()); err != nil {
		return OIDCClaims{}, err
	}

	policy, ok := policies[claims.Iss]
	if !ok {
		return OIDCClaims{}, ErrInvalidIssuer
	}
	if _, allowed := policy.allowedAlgs[alg]; !allowed {
		return OIDCClaims{}, fmt.Errorf("%w: %w: %q not allowed for issuer %q", ErrInvalidToken, ErrUnsupportedAlgorithm, alg, claims.Iss)
	}

	jwksURI := policy.jwksURI
	if jwksURI == "" {
		jwksURI, err = v.jwksURI(ctx, claims.Iss)
		if err != nil {
			return OIDCClaims{}, err
		}
	}
	key, err := v.signingKey(ctx, claims.Iss, jwksURI, header.Kid, alg, false)
	if err != nil {
		return OIDCClaims{}, err
	}
	if err := verifyRSASignature(alg, signingInput, signature, key); err != nil {
		key, refreshErr := v.signingKey(ctx, claims.Iss, jwksURI, header.Kid, alg, true)
		if refreshErr != nil {
			return OIDCClaims{}, refreshErr
		}
		if retryErr := verifyRSASignature(alg, signingInput, signature, key); retryErr != nil {
			return OIDCClaims{}, retryErr
		}
	}

	return claims, nil
}

func parseJWT(rawToken string) (jwtHeader, OIDCClaims, []byte, []byte, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: expected JWT with three parts", ErrInvalidToken)
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: decode header: %v", ErrInvalidToken, err)
	}
	header, err := decodeJWTHeader(headerBytes)
	if err != nil {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: decode header: %v", ErrInvalidToken, err)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: decode claims: %v", ErrInvalidToken, err)
	}
	claims, err := decodeOIDCClaims(payloadBytes)
	if err != nil {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: decode claims: %v", ErrInvalidToken, err)
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return jwtHeader{}, OIDCClaims{}, nil, nil, fmt.Errorf("%w: decode signature: %v", ErrInvalidToken, err)
	}

	return header, claims, []byte(parts[0] + "." + parts[1]), signature, nil
}

func decodeJWTHeader(raw []byte) (jwtHeader, error) {
	var header jwtHeader
	if !utf8.Valid(raw) {
		return header, errors.New("header must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return header, errors.New("header must be a JSON object")
	}
	destinations := map[string]*string{
		"alg": &header.Alg,
		"kid": &header.Kid,
		"typ": &header.Typ,
	}
	forbidden := map[string]struct{}{
		"jwk":  {},
		"jku":  {},
		"x5u":  {},
		"x5c":  {},
		"crit": {},
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return header, err
		}
		name := token.(string)
		foldedName := strings.ToLower(name)
		if _, duplicate := seen[foldedName]; duplicate {
			return header, errors.New("duplicate header field")
		}
		seen[foldedName] = struct{}{}

		if _, banned := forbidden[foldedName]; banned {
			return header, fmt.Errorf("forbidden header field %q", foldedName)
		}

		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return header, err
		}
		destination, known := destinations[foldedName]
		if !known {
			continue
		}
		if name != foldedName || bytes.Equal(value, []byte("null")) {
			return header, fmt.Errorf("invalid %s header field", foldedName)
		}
		if err := json.Unmarshal(value, destination); err != nil {
			return header, fmt.Errorf("invalid %s header field type", name)
		}
		if !validOIDCClaimString(*destination) {
			return header, fmt.Errorf("invalid %s header field value", name)
		}
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return header, errors.New("incomplete header object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return header, errors.New("unexpected data after header object")
	}
	return header, nil
}

func decodeOIDCClaims(payload []byte) (OIDCClaims, error) {
	var claims OIDCClaims
	if !utf8.Valid(payload) {
		return claims, errors.New("claims must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return claims, errors.New("claims must be a JSON object")
	}
	destinations := map[string]interface{}{
		"iss": &claims.Iss, "aud": &claims.Aud, "sub": &claims.Sub,
		"exp": &claims.Exp, "nbf": &claims.Nbf, "iat": &claims.Iat, "jti": &claims.Jti,
		"repository": &claims.Repository, "repository_owner": &claims.RepositoryOwner,
		"workflow_ref": &claims.WorkflowRef, "job_workflow_ref": &claims.JobWorkflowRef,
		"actor": &claims.Actor, "ref": &claims.Ref, "sha": &claims.SHA,
		"event_name": &claims.EventName, "run_attempt": &claims.RunAttempt,
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return claims, err
		}
		name := token.(string)
		foldedName := strings.ToLower(name)
		if _, duplicate := seen[foldedName]; duplicate {
			return claims, errors.New("duplicate claim name")
		}
		seen[foldedName] = struct{}{}

		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return claims, err
		}
		destination, known := destinations[foldedName]
		if !known {
			continue
		}
		if name != foldedName || bytes.Equal(value, []byte("null")) {
			return claims, fmt.Errorf("invalid %s claim", foldedName)
		}
		if err := json.Unmarshal(value, destination); err != nil {
			return claims, fmt.Errorf("invalid %s claim type", name)
		}
		if str, ok := destination.(*string); ok && !validOIDCClaimString(*str) {
			return claims, fmt.Errorf("invalid %s claim value", name)
		}
		if timestamp, ok := destination.(*int64); ok && (*timestamp <= 0 || *timestamp > maxOIDCTimestamp) {
			return claims, fmt.Errorf("invalid %s claim value", name)
		}
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return claims, errors.New("incomplete claims object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return claims, errors.New("unexpected data after claims object")
	}
	return claims, nil
}

func validOIDCClaimString(value string) bool {
	return value != "" && value == strings.TrimSpace(value) &&
		strings.IndexFunc(value, unicode.IsControl) == -1
}

func ValidateOIDCClaims(claims OIDCClaims, expectedAudience string, allowedIssuers []string) error {
	if !validOIDCClaimString(claims.Sub) {
		return ErrInvalidSubject
	}

	if !audienceMatches(claims.Aud, expectedAudience) {
		return ErrInvalidAudience
	}

	if !validOIDCClaimString(claims.Iss) {
		return ErrInvalidIssuer
	}
	for _, issuer := range allowedIssuers {
		if claims.Iss == issuer {
			return nil
		}
	}
	return ErrInvalidIssuer
}

func validateOIDCTimeClaims(claims OIDCClaims, now time.Time) error {
	if (claims.Nbf != 0 && claims.Nbf >= claims.Exp) ||
		(claims.Iat != 0 && claims.Iat >= claims.Exp) {
		return ErrInvalidToken
	}
	if claims.Exp == 0 || !now.Before(time.Unix(claims.Exp, 0)) {
		return ErrTokenExpired
	}
	if (claims.Nbf != 0 && now.Before(time.Unix(claims.Nbf, 0))) ||
		(claims.Iat != 0 && now.Before(time.Unix(claims.Iat, 0))) {
		return ErrTokenNotValidYet
	}
	return nil
}

func audienceMatches(value interface{}, expected string) bool {
	switch typed := value.(type) {
	case string:
		return validOIDCClaimString(typed) && (expected == "" || typed == expected)
	case []interface{}:
		matched := false
		for _, item := range typed {
			itemString, ok := item.(string)
			if !ok || !validOIDCClaimString(itemString) {
				return false
			}
			matched = matched || expected == "" || itemString == expected
		}
		return matched
	}
	return false
}

// AuthorizeOIDCPolicy enforces broker.api.oidcPolicy against verified claims.
// Empty policy (no repositories and no owners) allows any authenticated identity.
// When either allowlist is non-empty, the caller must match at least one entry.
func AuthorizeOIDCPolicy(claims OIDCClaims, policy model.OIDCPolicyConfig) error {
	if actors := normalizeAllowlist(policy.AllowedActors); len(actors) > 0 && !matchActor(claims.Actor, actors) {
		return ErrOIDCPolicyDenied
	}
	repos := normalizeAllowlist(policy.AllowedRepositories)
	owners := normalizeAllowlist(policy.AllowedOwners)
	if len(repos) == 0 && len(owners) == 0 {
		return nil
	}

	repository := claims.EffectiveRepository()
	owner := claims.EffectiveOwner()

	if len(repos) > 0 && matchAllowlist(repository, repos) {
		return nil
	}
	if len(owners) > 0 && matchAllowlist(owner, owners) {
		return nil
	}
	return ErrOIDCPolicyDenied
}

// matchActor compares a GitHub login exactly (case-insensitive), without the
// wildcard forms the repository allowlist accepts.
func matchActor(actor string, allowed []string) bool {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return false
	}
	for _, entry := range allowed {
		if strings.EqualFold(entry, actor) {
			return true
		}
	}
	return false
}

func normalizeAllowlist(entries []string) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func matchAllowlist(value string, patterns []string) bool {
	if value == "" {
		return false
	}
	for _, pattern := range patterns {
		if matchAllowlistPattern(value, pattern) {
			return true
		}
	}
	return false
}

// matchAllowlistPattern supports exact match and a single trailing "/*" or "*" wildcard.
func matchAllowlistPattern(value, pattern string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "/*")
		if prefix == "" {
			return true
		}
		return value == prefix || strings.HasPrefix(value, prefix+"/")
	}
	if strings.HasSuffix(pattern, "*") && !strings.Contains(pattern[:len(pattern)-1], "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(value, prefix)
	}
	return value == pattern
}

// OwnershipAllows reports whether the caller may access an allocation.
// Unbound allocations (no stored subject) remain readable by any authenticated
// or anonymous caller. When a subject is bound, the caller must share the same
// subject, or the same repository when both sides have a repository claim.
func OwnershipAllows(claims OIDCClaims, status model.AllocationStatus) bool {
	if status.Subject == "" {
		return true
	}
	if claims.Sub == "" {
		return false
	}
	if claims.Sub == status.Subject {
		return true
	}
	repo := claims.EffectiveRepository()
	if status.Repository != "" && repo != "" && status.Repository == repo {
		return true
	}
	return false
}

func (v *OIDCVerifier) jwksURI(ctx context.Context, issuer string) (string, error) {
	now := v.now()

	v.mu.Lock()
	if cached, ok := v.discovery[issuer]; ok && now.Before(cached.expires) {
		v.mu.Unlock()
		return cached.jwksURI, nil
	}
	v.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	res, err := v.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oidc discovery status %d", res.StatusCode)
	}

	var doc discoveryDocument
	if err := httpx.DecodeJSON(res, maxOIDCDocumentBytes, &doc); err != nil {
		return "", err
	}
	if doc.Issuer != "" && doc.Issuer != issuer {
		return "", fmt.Errorf("%w: discovery issuer mismatch", ErrInvalidIssuer)
	}
	if doc.JWKSURI == "" {
		return "", fmt.Errorf("%w: discovery document missing jwks_uri", ErrInvalidToken)
	}

	v.mu.Lock()
	v.discovery[issuer] = cachedDiscovery{jwksURI: doc.JWKSURI, expires: now.Add(oidcCacheTTL)}
	v.mu.Unlock()

	return doc.JWKSURI, nil
}

func (v *OIDCVerifier) signingKey(ctx context.Context, issuer, jwksURI, kid string, alg JWTAlgorithm, forceRefresh bool) (*rsa.PublicKey, error) {
	keys, err := v.jwks(ctx, issuer, jwksURI, forceRefresh)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if key.Kid != kid {
			continue
		}
		if key.Kty != "RSA" || (key.Use != "" && key.Use != "sig") {
			return nil, ErrInvalidToken
		}
		if key.Alg != "" && key.Alg != string(alg) {
			return nil, fmt.Errorf("%w: %w: jwk alg %q does not match %q", ErrInvalidToken, ErrUnsupportedAlgorithm, key.Alg, alg)
		}
		return rsaPublicKey(key)
	}
	if !forceRefresh {
		return v.signingKey(ctx, issuer, jwksURI, kid, alg, true)
	}
	return nil, fmt.Errorf("%w: signing key not found", ErrInvalidSignature)
}

func (v *OIDCVerifier) jwks(ctx context.Context, issuer, jwksURI string, forceRefresh bool) ([]jwkKey, error) {
	now := v.now()

	v.mu.Lock()
	cached, haveCached := v.keys[issuer]
	if haveCached && !forceRefresh && cached.jwksURI == jwksURI && now.Before(cached.expires) {
		v.mu.Unlock()
		return cached.keys, nil
	}
	if forceRefresh {
		last, refreshed := v.lastForcedRefresh[issuer]
		if haveCached && cached.jwksURI == jwksURI && refreshed && now.Sub(last) < jwksForcedRefreshCooldown {
			v.mu.Unlock()
			return cached.keys, nil
		}
		if v.lastForcedRefresh == nil {
			v.lastForcedRefresh = make(map[string]time.Time)
		}
		v.lastForcedRefresh[issuer] = now
	}
	v.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return nil, err
	}
	res, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks status %d", res.StatusCode)
	}

	var doc jwksDocument
	if err := httpx.DecodeJSON(res, maxOIDCDocumentBytes, &doc); err != nil {
		return nil, err
	}
	if len(doc.Keys) == 0 {
		return nil, fmt.Errorf("%w: jwks has no keys", ErrInvalidToken)
	}

	v.mu.Lock()
	v.keys[issuer] = cachedJWKS{jwksURI: jwksURI, keys: doc.Keys, expires: now.Add(oidcCacheTTL)}
	v.mu.Unlock()

	return doc.Keys, nil
}

func rsaPublicKey(key jwkKey) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid rsa modulus", ErrInvalidToken)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid rsa exponent", ErrInvalidToken)
	}
	exponent := 0
	for _, b := range eBytes {
		exponent = exponent<<8 + int(b)
	}
	if exponent == 0 {
		return nil, fmt.Errorf("%w: invalid rsa exponent", ErrInvalidToken)
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: exponent}
	if pub.N.BitLen() < minRSAKeyBits {
		return nil, fmt.Errorf("%w: rsa key too small", ErrInvalidToken)
	}
	return pub, nil
}

func verifyRSASignature(alg JWTAlgorithm, signingInput, signature []byte, key *rsa.PublicKey) error {
	if key == nil || key.N == nil || key.N.BitLen() < minRSAKeyBits {
		return ErrInvalidSignature
	}
	switch alg {
	case JWTAlgRS256:
		digest := sha256.Sum256(signingInput)
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
			return ErrInvalidSignature
		}
		return nil
	case JWTAlgPS256:
		digest := sha256.Sum256(signingInput)
		if err := rsa.VerifyPSS(key, crypto.SHA256, digest[:], signature, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA256,
		}); err != nil {
			return ErrInvalidSignature
		}
		return nil
	case JWTAlgPS384:
		digest := sha512.Sum384(signingInput)
		if err := rsa.VerifyPSS(key, crypto.SHA384, digest[:], signature, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA384,
		}); err != nil {
			return ErrInvalidSignature
		}
		return nil
	case JWTAlgPS512:
		digest := sha512.Sum512(signingInput)
		if err := rsa.VerifyPSS(key, crypto.SHA512, digest[:], signature, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       crypto.SHA512,
		}); err != nil {
			return ErrInvalidSignature
		}
		return nil
	default:
		return fmt.Errorf("%w: %w: %q", ErrInvalidToken, ErrUnsupportedAlgorithm, alg)
	}
}
