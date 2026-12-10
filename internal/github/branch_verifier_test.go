package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBranchVerifierOnlyReadsAllowedMain(t *testing.T) {
	verifier, err := NewBranchVerifier(secrets{"verify": {DefaultTokenKey: "must-not-be-used"}}, "verify", []string{"owner/home", "owner/mediahouse"})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range [][2]string{{"other/home", "main"}, {"owner/home", "feature"}} {
		_, err := verifier(context.Background(), target[0], target[1])
		if err == nil || err.Error() != "branch verifier only reads main in an allowed repository" {
			t.Fatalf("target %v: %v", target, err)
		}
	}
	if _, err := verifier(context.Background(), "owner/home", "main"); err == nil || !strings.Contains(err.Error(), "branch verification requires a dedicated GitHub App key and installation IDs") {
		t.Fatalf("fallback permitted or unexpected error: %v", err)
	}
}

func TestBranchVerifierInstallationTokenScope(t *testing.T) {
	_, pem := testRSAKey(t)
	now := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/42/access_tokens" || r.Method != http.MethodPost {
			t.Errorf("unexpected token endpoint %s %s", r.Method, r.URL.Path)
		}
		var scope map[string]any
		if err := json.NewDecoder(r.Body).Decode(&scope); err != nil {
			t.Error(err)
		}
		wanted := map[string]any{"permissions": map[string]any{"contents": "read"}, "repositories": []any{"mediahouse"}}
		if !reflect.DeepEqual(scope, wanted) {
			t.Errorf("scope: %v", scope)
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"token": "temporary", "expires_at": now.Add(time.Hour)})
	}))
	defer server.Close()
	src, _ := newTestSource(t, secrets{"gh": {AppIDKey: "14", InstallationIDKey: "42", PrivateKeyKey: pem}}, "", "", server, now)
	src.branchRepository = "mediahouse"
	if token, err := src.Token(context.Background()); err != nil || token != "temporary" {
		t.Fatalf("mint failed: %v", err)
	}
}
