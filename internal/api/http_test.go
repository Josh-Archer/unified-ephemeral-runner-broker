package api

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	codebuildbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/codebuild"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/prometheus/client_golang/prometheus"
)

type httpMissingSecretReader struct{}

func (httpMissingSecretReader) ReadSecret(context.Context, string) (map[string]string, error) {
	return nil, errors.New("secret not found")
}

func newTestServer(t *testing.T, service *Service) *Server {
	t.Helper()

	previousRegisterer := prometheus.DefaultRegisterer
	previousGatherer := prometheus.DefaultGatherer
	registry := prometheus.NewRegistry()
	prometheus.DefaultRegisterer = registry
	prometheus.DefaultGatherer = registry
	t.Cleanup(func() {
		prometheus.DefaultRegisterer = previousRegisterer
		prometheus.DefaultGatherer = previousGatherer
	})

	return NewServer(service, nil, "", true)
}

func configureSignedOIDC(t *testing.T, server *Server, key *rsa.PrivateKey, kid string, now time.Time) *httptest.Server {
	t.Helper()

	issuer := newOIDCTestIssuer(t, key, kid)
	server.allowAnon = false
	server.allowedIssuers = []string{issuer.URL}
	server.expectedAud = "uecb-broker"
	server.oidcVerifier = NewOIDCVerifier()
	server.oidcVerifier.now = func() time.Time { return now }
	return issuer
}

func TestHandleAllocationsAcceptsStringJobTimeout(t *testing.T) {
	service := newServiceWithConfig(nil)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	server := newTestServer(t, service)

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	request.Header.Set(correlationIDHeader, "test-correlation")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var allocation model.AllocationStatus
	if err := json.NewDecoder(recorder.Body).Decode(&allocation); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("expected ARC backend, got %s", allocation.SelectedBackend)
	}

	if allocation.CorrelationID != "test-correlation" {
		t.Fatalf("expected response correlation id to be preserved, got %q", allocation.CorrelationID)
	}

	if recorder.Header().Get(correlationIDHeader) != "test-correlation" {
		t.Fatalf("expected response header correlation id to be preserved, got %q", recorder.Header().Get(correlationIDHeader))
	}

	wantExpiry := time.Unix(1000, 0).Add(15 * time.Minute)
	if !allocation.ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("expected expiry %s, got %s", wantExpiry, allocation.ExpiresAt)
	}
}

func TestHandleAllocationsBackendAutoUsesNormalSelection(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"lite","backend":"auto"}`))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201 for backend=auto, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var allocation model.AllocationStatus
	if err := json.NewDecoder(recorder.Body).Decode(&allocation); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if allocation.SelectedBackend != model.BackendARC {
		t.Fatalf("backend=auto selected %s, want ARC-first selection", allocation.SelectedBackend)
	}
}

func TestHandleAllocationsReturnsAcceptedForQueuedTransientFailure(t *testing.T) {
	cfg := config.Default()
	cfg.Broker.Queue.Enabled = true
	cfg.Broker.Queue.RetryAfter = time.Second
	cfg.Pools[0].Backends[model.BackendARC] = model.BackendConfig{
		Enabled:    true,
		Healthy:    true,
		MaxRunners: 1,
		Template:   "arc-full",
	}
	service := NewService(cfg, backend.NewRegistry(&sequenceBackend{
		testBackend: testBackend{name: model.BackendARC},
		errs:        []error{backend.NewClassifiedError(backend.FailureReasonTransport, errors.New("temporary transport failure"))},
	}), nil)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	server := newTestServer(t, service)
	handler := server.Handler()

	second := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	secondRecorder := httptest.NewRecorder()
	handler.ServeHTTP(secondRecorder, second)
	if secondRecorder.Code != http.StatusAccepted {
		t.Fatalf("expected queued transient failure to return 202, got %d: %s", secondRecorder.Code, secondRecorder.Body.String())
	}
	if secondRecorder.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header for queued allocation")
	}
	var allocation model.AllocationStatus
	if err := json.NewDecoder(secondRecorder.Body).Decode(&allocation); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if allocation.State != model.StatePending {
		t.Fatalf("expected pending state, got %+v", allocation)
	}
}

func TestHandleAllocationsRejectsForgedOIDCToken(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	now := time.Unix(2000, 0)
	issuer := configureSignedOIDC(t, server, mustRSAKey(t), "test-key", now)

	payload := fmt.Sprintf(`{"iss":%q,"aud":"uecb-broker","sub":"repo:example/repo:ref","exp":%d}`, issuer.URL, now.Add(time.Hour).Unix())
	token := fmt.Sprintf("header.%s.signature", base64.RawURLEncoding.EncodeToString([]byte(payload)))

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected forged token to return 401, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestHandleAllocationsAcceptsSignedOIDCToken(t *testing.T) {
	service := newServiceWithConfig(nil)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	server := newTestServer(t, service)
	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	issuer := configureSignedOIDC(t, server, key, "test-key", now)
	token := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:example/repo:ref:refs/heads/main",
		Repository:      "example/repo",
		RepositoryOwner: "example",
		Exp:             now.Add(time.Hour).Unix(),
		Nbf:             now.Add(-time.Minute).Unix(),
	})

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected signed token allocation to return 201, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var allocation model.AllocationStatus
	if err := json.NewDecoder(recorder.Body).Decode(&allocation); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if allocation.Subject != "repo:example/repo:ref:refs/heads/main" {
		t.Fatalf("expected subject bound on allocation, got %q", allocation.Subject)
	}
	if allocation.Repository != "example/repo" {
		t.Fatalf("expected repository bound on allocation, got %q", allocation.Repository)
	}
	if allocation.Owner != "example" {
		t.Fatalf("expected owner bound on allocation, got %q", allocation.Owner)
	}
}

func TestHandleAllocationsEnforcesOIDCPolicyAllowAndDeny(t *testing.T) {
	service := newServiceWithConfig(nil)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	server := newTestServer(t, service)
	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	issuer := configureSignedOIDC(t, server, key, "test-key", now)
	server.oidcPolicy = model.OIDCPolicyConfig{
		AllowedRepositories: []string{"allowed/repo"},
		AllowedOwners:       []string{"allowed-org"},
	}

	allowedToken := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:allowed/repo:ref:refs/heads/main",
		Repository:      "allowed/repo",
		RepositoryOwner: "allowed",
		Exp:             now.Add(time.Hour).Unix(),
	})
	deniedToken := signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:evil/repo:ref:refs/heads/main",
		Repository:      "evil/repo",
		RepositoryOwner: "evil",
		Exp:             now.Add(time.Hour).Unix(),
	})

	allowedReq := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	allowedReq.Header.Set("Authorization", "Bearer "+allowedToken)
	allowedRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(allowedRec, allowedReq)
	if allowedRec.Code != http.StatusCreated {
		t.Fatalf("expected allowed repo to allocate, got %d: %s", allowedRec.Code, allowedRec.Body.String())
	}

	deniedReq := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	deniedReq.Header.Set("Authorization", "Bearer "+deniedToken)
	deniedRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(deniedRec, deniedReq)
	if deniedRec.Code != http.StatusForbidden {
		t.Fatalf("expected policy denial 403, got %d: %s", deniedRec.Code, deniedRec.Body.String())
	}
}

func TestHandleAllocationRejectsCrossTenantOwnership(t *testing.T) {
	service := newServiceWithConfig(nil)
	service.now = func() time.Time { return time.Unix(1000, 0) }
	server := newTestServer(t, service)
	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	issuer := configureSignedOIDC(t, server, key, "test-key", now)
	server.allowAnon = true

	ownerClaims := OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:owner/repo:ref:refs/heads/main",
		Repository:      "owner/repo",
		RepositoryOwner: "owner",
		Exp:             now.Add(time.Hour).Unix(),
	}
	otherClaims := OIDCClaims{
		Iss:             issuer.URL,
		Aud:             "uecb-broker",
		Sub:             "repo:other/repo:ref:refs/heads/main",
		Repository:      "other/repo",
		RepositoryOwner: "other",
		Exp:             now.Add(time.Hour).Unix(),
	}
	ownerToken := signedOIDCToken(t, key, "test-key", ownerClaims)
	otherToken := signedOIDCToken(t, key, "test-key", otherClaims)

	allocReq := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	allocReq.Header.Set("Authorization", "Bearer "+ownerToken)
	allocRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(allocRec, allocReq)
	if allocRec.Code != http.StatusCreated {
		t.Fatalf("expected allocation 201, got %d: %s", allocRec.Code, allocRec.Body.String())
	}
	var allocation model.AllocationStatus
	if err := json.NewDecoder(allocRec.Body).Decode(&allocation); err != nil {
		t.Fatalf("decode allocation: %v", err)
	}

	// Every allocation-by-ID route requires an authenticated owner.
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "get", method: http.MethodGet, path: "/v1/allocations/" + allocation.ID},
		{name: "cancel", method: http.MethodPost, path: "/v1/allocations/" + allocation.ID + "/cancel"},
		{name: "complete", method: http.MethodPost, path: "/v1/allocations/" + allocation.ID + "/complete", body: `{"state":"completed"}`},
		{name: "register", method: http.MethodPost, path: "/v1/allocations/" + allocation.ID + "/register"},
		{name: "claim", method: http.MethodPost, path: "/v1/allocations/" + allocation.ID + "/claim"},
	} {
		anonymousReq := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		anonymousRec := httptest.NewRecorder()
		server.Handler().ServeHTTP(anonymousRec, anonymousReq)
		if anonymousRec.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401 for anonymous access, got %d: %s", tc.name, anonymousRec.Code, anonymousRec.Body.String())
		}

		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer "+otherToken)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403 for cross-tenant access, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Owner can still get and complete.
	getReq := httptest.NewRequest(http.MethodGet, "/v1/allocations/"+allocation.ID, nil)
	getReq.Header.Set("Authorization", "Bearer "+ownerToken)
	getRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("owner get expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}

	completeReq := httptest.NewRequest(http.MethodPost, "/v1/allocations/"+allocation.ID+"/complete", bytes.NewBufferString(`{"state":"completed"}`))
	completeReq.Header.Set("Authorization", "Bearer "+ownerToken)
	completeRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(completeRec, completeReq)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("owner complete expected 200, got %d: %s", completeRec.Code, completeRec.Body.String())
	}
}

func TestMetricsExposeAllocationSignals(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	handler := server.Handler()

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"15m"}`))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected allocation to succeed, got %d: %s", recorder.Code, recorder.Body.String())
	}

	metrics := httptest.NewRecorder()
	handler.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metrics.Body.String()

	for _, metric := range []string{
		`uecb_allocations_total{backend="arc",pool="full",result="success"} 1`,
		`uecb_queue_depth{pool="full",state="ready"} 1`,
		`uecb_capacity_utilization_ratio{backend="arc",pool="full"} 0.25`,
		`uecb_http_requests_total{method="POST",route="/v1/allocations",status="Created"} 1`,
		`uecb_allocation_latency_seconds_bucket`,
		`uecb_launch_latency_seconds_bucket`,
		`uecb_registration_latency_seconds_bucket`,
	} {
		if !strings.Contains(body, metric) {
			t.Fatalf("expected metrics to contain %q, got:\n%s", metric, body)
		}
	}
}

func TestMetricsExposeBackendAdmissionSignals(t *testing.T) {
	cfg := config.Default()
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		for name, backendCfg := range cfg.Pools[index].Backends {
			backendCfg.Enabled = false
			cfg.Pools[index].Backends[name] = backendCfg
		}
		codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 1
		codebuildCfg.CircuitBreaker.Enabled = true
		codebuildCfg.CircuitBreaker.FailureThreshold = 1
		cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg
	}

	service := NewService(
		cfg,
		backend.NewRegistry(failingBackend{
			testBackend: testBackend{name: model.BackendCodeBuild},
			err:         backend.NewClassifiedError(backend.FailureReasonTimeout, context.DeadlineExceeded),
		}),
		nil,
	)
	server := newTestServer(t, service)
	handler := server.Handler()

	first := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"lite","backend":"codebuild","job_timeout":"5m"}`))
	firstRecorder := httptest.NewRecorder()
	handler.ServeHTTP(firstRecorder, first)
	if firstRecorder.Code != http.StatusBadRequest {
		t.Fatalf("expected first allocation to fail, got %d: %s", firstRecorder.Code, firstRecorder.Body.String())
	}

	second := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"lite","backend":"codebuild","job_timeout":"5m"}`))
	secondRecorder := httptest.NewRecorder()
	handler.ServeHTTP(secondRecorder, second)
	if secondRecorder.Code != http.StatusBadRequest {
		t.Fatalf("expected second allocation to be rejected, got %d: %s", secondRecorder.Code, secondRecorder.Body.String())
	}

	metrics := httptest.NewRecorder()
	handler.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metrics.Body.String()
	for _, metric := range []string{
		`uecb_backend_circuit_state{backend="codebuild",pool="lite",state="open"} 1`,
		`uecb_backend_circuit_transitions_total{backend="codebuild",from="closed",pool="lite",reason="timeout",to="open"} 1`,
		`uecb_backend_admission_rejections_total{backend="codebuild",pool="lite",reason="circuit-open"} 1`,
	} {
		if !strings.Contains(body, metric) {
			t.Fatalf("expected metrics to contain %q, got:\n%s", metric, body)
		}
	}
}

func TestHandleAllocationsRejectsMissingExternalBackendSecret(t *testing.T) {
	cfg := config.Default()
	for index := range cfg.Pools {
		if cfg.Pools[index].Name != model.PoolLite {
			continue
		}
		codebuildCfg := cfg.Pools[index].Backends[model.BackendCodeBuild]
		codebuildCfg.Enabled = true
		cfg.Pools[index].Backends[model.BackendCodeBuild] = codebuildCfg
	}

	service := NewService(
		cfg,
		backend.NewRegistry(
			testBackend{name: model.BackendARC},
			codebuildbackend.New(cfg, httpMissingSecretReader{}),
		),
		nil,
	)
	server := newTestServer(t, service)

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"lite","backend":"codebuild","job_timeout":"5m"}`))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", recorder.Code, recorder.Body.String())
	}

	if !strings.Contains(recorder.Body.String(), "secret not found") {
		t.Fatalf("expected secret error, got %s", recorder.Body.String())
	}
}

func allocationTestToken(t *testing.T, server *Server) string {
	t.Helper()

	now := time.Unix(2000, 0)
	key := mustRSAKey(t)
	issuer := configureSignedOIDC(t, server, key, "test-key", now)
	return signedOIDCToken(t, key, "test-key", OIDCClaims{
		Iss: issuer.URL,
		Aud: "uecb-broker",
		Sub: "repo:example/repo:ref:refs/heads/main",
		Exp: now.Add(time.Hour).Unix(),
	})
}

func TestHandleAllocationCompleteMarksAllocationCompleted(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	token := allocationTestToken(t, server)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("allocation failed: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations/"+allocation.ID+"/complete", bytes.NewBufferString(`{"state":"completed","reason":"job done"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recorder.Code, recorder.Body.String())
	}

	var completed model.AllocationStatus
	if err := json.NewDecoder(recorder.Body).Decode(&completed); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if completed.State != model.StateCompleted {
		t.Fatalf("expected completed state, got %q", completed.State)
	}
}

func TestHandleAllocationCompleteReturnsNotFoundWhenAllocationMissing(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	token := allocationTestToken(t, server)

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations/missing-id/complete", bytes.NewBufferString(`{"state":"completed"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestHandleAllocationCompleteRejectsUnknownState(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	token := allocationTestToken(t, server)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("allocation failed: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/allocations/"+allocation.ID+"/complete", bytes.NewBufferString(`{"state":"invalid-state"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestHandleAllocationRegisterAndClaim(t *testing.T) {
	service := newServiceWithConfig(nil)
	server := newTestServer(t, service)
	token := allocationTestToken(t, server)

	allocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolFull,
		JobTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("allocation failed: %v", err)
	}

	// Register
	regReq := httptest.NewRequest(http.MethodPost, "/v1/allocations/"+allocation.ID+"/register", nil)
	regReq.Header.Set("Authorization", "Bearer "+token)
	regRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(regRec, regReq)

	if regRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", regRec.Code, regRec.Body.String())
	}
	var regStatus model.AllocationStatus
	if err := json.Unmarshal(regRec.Body.Bytes(), &regStatus); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if regStatus.RegisteredAt == nil {
		t.Fatal("expected registered_at to be set")
	}

	// Claim
	claimReq := httptest.NewRequest(http.MethodPost, "/v1/allocations/"+allocation.ID+"/claim", nil)
	claimReq.Header.Set("Authorization", "Bearer "+token)
	claimRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(claimRec, claimReq)

	if claimRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", claimRec.Code, claimRec.Body.String())
	}
	var claimStatus model.AllocationStatus
	if err := json.Unmarshal(claimRec.Body.Bytes(), &claimStatus); err != nil {
		t.Fatalf("decode claim response: %v", err)
	}
	if claimStatus.ClaimedAt == nil {
		t.Fatal("expected claimed_at to be set")
	}
}
