package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

func TestSignedAPIWorkflowAdmission(t *testing.T) {
	now := time.Unix(2000, 0)
	policy := &model.APIWorkflowAdmissionConfig{Repository: "example/repo", Actor: "example-owner", WorkflowRef: "example/repo/.github/workflows/stage.yml@refs/heads/main", SHA: strings.Repeat("1", 40), ExpiresAt: now.Add(time.Minute)}
	service := newServiceWithConfig(func(pool *model.PoolConfig) {
		if pool.Name == model.PoolFull {
			pool.APIWorkflowAdmission = policy
		}
	})
	service.now = func() time.Time { return now }
	server := newTestServer(t, service)
	key := mustRSAKey(t)
	issuer := configureSignedOIDC(t, server, key, "test-key", now)
	valid := OIDCClaims{Iss: issuer.URL, Aud: "uecb-broker", Sub: "repo:example/repo:ref:refs/heads/main", Exp: now.Add(time.Hour).Unix(),
		Repository: policy.Repository, Actor: policy.Actor, WorkflowRef: policy.WorkflowRef, SHA: policy.SHA, Ref: "refs/heads/main",
		EventName: "workflow_dispatch", RunAttempt: "1"}
	for _, test := range []struct {
		name string
		edit func(*OIDCClaims)
	}{
		{"other repo", func(c *OIDCClaims) { c.Repository = "other/repo" }},
		{"no explicit repo", func(c *OIDCClaims) { c.Repository = "" }},
		{"other actor", func(c *OIDCClaims) { c.Actor = "other-owner" }},
		{"other workflow", func(c *OIDCClaims) { c.WorkflowRef = "example/repo/.github/workflows/other.yml@refs/heads/main" }},
		{"reusable masquerade", func(c *OIDCClaims) { c.JobWorkflowRef = c.WorkflowRef; c.WorkflowRef = "" }},
		{"other ref", func(c *OIDCClaims) { c.Ref = "refs/heads/feature" }},
		{"different sha", func(c *OIDCClaims) { c.SHA = strings.Repeat("2", 40) }},
		{"push", func(c *OIDCClaims) { c.EventName = "push" }},
		{"rerun", func(c *OIDCClaims) { c.RunAttempt = "2" }},
		{"no first-attempt proof", func(c *OIDCClaims) { c.RunAttempt = "" }},
		{"anonymous", nil},
		{"signed exact", func(c *OIDCClaims) {}},
		{"closed window", func(c *OIDCClaims) { policy.ExpiresAt = now }},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/allocations", bytes.NewBufferString(`{"pool":"full","job_timeout":"5m"}`))
			if test.edit != nil {
				claims := valid
				test.edit(&claims)
				req.Header.Set("Authorization", "Bearer "+signedOIDCToken(t, key, "test-key", claims))
			}
			rr := httptest.NewRecorder()
			before := len(service.store.List())
			server.Handler().ServeHTTP(rr, req)
			if test.name == "signed exact" {
				if rr.Code != http.StatusCreated {
					t.Fatalf("exact signed request: %d %s", rr.Code, rr.Body.String())
				}
			} else if (rr.Code != http.StatusForbidden && !(test.name == "anonymous" && rr.Code == http.StatusUnauthorized)) || len(service.store.List()) != before {
				t.Fatalf("denied request must not enqueue or allocate: %d %s", rr.Code, rr.Body.String())
			}
		})
	}
	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull}); err != errAPIWorkflowAdmissionDenied {
		t.Fatalf("internal/webhook caller with no verified principal: %v", err)
	}
}
