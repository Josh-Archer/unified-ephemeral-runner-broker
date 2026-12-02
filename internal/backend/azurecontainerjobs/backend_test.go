package azurecontainerjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type fixtureSecrets map[string]string

func (s fixtureSecrets) ReadSecret(context.Context, string) (map[string]string, error) { return s, nil }

type fixtureRegistrar struct {
	calls  []string
	labels []string
}

func (g *fixtureRegistrar) GenerateJITConfig(_ context.Context, _ model.GitHubScope, _, name string, labels []string) (github.JITConfig, error) {
	g.calls = append(g.calls, "generate:"+name)
	g.labels = labels
	return github.JITConfig{RunnerID: 42, Encoded: "fixture-jit-never-log"}, nil
}
func (g *fixtureRegistrar) DeleteRunner(_ context.Context, _ model.GitHubScope, id int64) error {
	g.calls = append(g.calls, fmt.Sprintf("delete:%d", id))
	return nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testBackend(t *testing.T, handler func(string, settings, *http.Request) (int, string)) (*Backend, *fixtureRegistrar, model.AllocationStatus, settings) {
	t.Helper()
	const id = "11111111-1111-1111-1111-111111111111"
	secret := fixtureSecrets{
		"tenant_id": id, "client_id": id, "subscription_id": id,
		"resource_group": "ci", "job_name": "ci-runner", "federated_token_file": "/var/run/secrets/azure/tokens/azure-identity-token",
		"runner_image": "ghcr.io/josh-archer/uecb-azure-container-apps-job@sha256:" + strings.Repeat("a", 64), "trusted_repositories": "example-org/runner-tests",
	}
	s, err := parseSettings(secret)
	if err != nil {
		t.Fatal(err)
	}
	g := &fixtureRegistrar{}
	cfg := model.BrokerConfig{
		GitHub: model.GitHubConfig{Scope: model.GitHubScope{Type: model.GitHubScopeRepository, Owner: "josh-archer", Repository: "home"}},
		Pools: []model.PoolConfig{{Name: model.PoolLite, Labels: []string{"self-hosted", "linux", "x64"}, Backends: map[model.BackendName]model.BackendConfig{
			model.BackendAzureContainerAppsJobs: {Enabled: true, Healthy: true, MaxRunners: 1, Registration: model.RunnerRegistrationJIT, SecretRef: "azure-jobs"},
		}}},
	}
	b := New(cfg, secret, g)
	b.client.readFile = func(s string) ([]byte, error) {
		if s != secret["federated_token_file"] {
			t.Fatalf("unexpected token file: %s", s)
		}
		return []byte("fixture-assertion"), nil
	}
	b.client.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		var status int
		var body string
		switch r.URL.Host {
		case "login.microsoftonline.com":
			if r.URL.Path != "/"+id+"/oauth2/v2.0/token" || r.Method != http.MethodPost {
				t.Fatal("unexpected OAuth operation")
			}
			if err := r.ParseForm(); err != nil || r.Form.Get("scope") != "https://management.azure.com/.default" || r.Form.Get("client_assertion") != "fixture-assertion" || r.Form.Get("client_secret") != "" {
				t.Fatal("invalid projected-token exchange")
			}
			status, body = 200, `{"access_token":"fixture-token","expires_in":300}`
		case "management.azure.com":
			if r.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Fatal("missing ARM token")
			}
			status, body = handler(r.Method+" "+r.URL.Path, s, r)
		default:
			t.Fatal("credentials were about to leave Microsoft endpoints")
		}
		if status == 0 {
			return nil, errors.New("fixture-transport failure containing fixture-jit-never-log")
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	status := model.AllocationStatus{ID: "abc123", Pool: model.PoolLite, Repository: "example-org/runner-tests", RequestedLabels: []string{"linux", "ci"}}
	return b, g, status, s
}

func actualJob(s settings) string {
	return fmt.Sprintf(`{"id":%q,"identity":{"type":"None"},"properties":{"provisioningState":"Succeeded","workloadProfileName":"Consumption","configuration":{"triggerType":"Manual","replicaTimeout":600,"replicaRetryLimit":0,"manualTriggerConfig":{"parallelism":1,"replicaCompletionCount":1}},"template":{"containers":[{"name":"runner","image":%q,"resources":{"cpu":1,"memory":"2Gi"}}]}}}`, s.path(), s.image)
}

func TestProvisionAndCleanup(t *testing.T) {
	var calls []string
	b, g, status, s := testBackend(t, func(key string, s settings, r *http.Request) (int, string) {
		calls = append(calls, key)
		id := s.path() + "/executions/ci-runner-one"
		switch key {
		case "GET " + s.path():
			return 200, actualJob(s)
		case "GET " + s.path() + "/executions":
			return 200, `{"value":[]}`
		case "POST " + s.path() + "/start":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf(`{"containers":[{"env":[{"name":"UECB_JIT_CONFIG","value":"fixture-jit-never-log"}],"image":%q,"name":"runner","resources":{"cpu":1,"memory":"2Gi"}}]}`, s.image)
			var a, e any
			if json.Unmarshal(raw, &a) != nil || json.Unmarshal([]byte(want), &e) != nil || !reflect.DeepEqual(a, e) {
				t.Fatal("the start request was not pinned to the approved shape and exactly one JIT input")
			}
			return 200, fmt.Sprintf(`{"id":%q,"name":"ci-runner-one"}`, id)
		case "GET " + id:
			return 200, fmt.Sprintf(`{"id":%q,"properties":{"status":"Running"}}`, id)
		case "POST " + id + "/stop":
			return 202, ""
		default:
			t.Fatalf("unexpected ARM path %s", key)
			return 500, ""
		}
	})
	ctx := context.Background()
	got, err := b.Provision(ctx, model.AllocationRequest{JobTimeout: 5 * time.Minute, RequiredCapabilities: []string{"linux", "shell"}}, status)
	if err != nil {
		t.Fatal(err)
	}
	id := s.path() + "/executions/ci-runner-one"
	if got.Metadata[metaExecution] != id || got.Metadata[metaRunnerID] != "42" || strings.Contains(fmt.Sprint(got.Metadata), "fixture-jit") {
		t.Fatal("unexpected allocation metadata")
	}
	if want := []string{"self-hosted", "linux", "x64", "ci", got.RunnerLabel}; !reflect.DeepEqual(want, g.labels) {
		t.Fatal(g.labels)
	}
	status.Metadata = got.Metadata
	if err := b.Cleanup(ctx, status); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET " + s.path(), "GET " + s.path() + "/executions", "POST " + s.path() + "/start", "GET " + id, "POST " + id + "/stop"}
	if !reflect.DeepEqual(want, calls) || !reflect.DeepEqual(g.calls, []string{"generate:" + got.RunnerLabel, "delete:42"}) {
		t.Fatal(calls, g.calls)
	}
}

func TestAdmissionGuards(t *testing.T) {
	for _, c := range []struct {
		name      string
		alter     func(*model.AllocationRequest, *model.AllocationStatus)
		mutate    func(string) string
		inventory string
	}{
		{name: "untrusted repository", alter: func(_ *model.AllocationRequest, s *model.AllocationStatus) { s.Repository = "other/repo" }},
		{name: "too long", alter: func(r *model.AllocationRequest, _ *model.AllocationStatus) { r.JobTimeout = 9 * time.Minute }},
		{name: "docker", alter: func(r *model.AllocationRequest, _ *model.AllocationStatus) {
			r.RequiredCapabilities = []string{"docker"}
		}},
		{name: "job shape expired", mutate: func(s string) string { return strings.Replace(s, `"replicaTimeout":600`, `"replicaTimeout":999`, 1) }},
		{name: "environment injection", mutate: func(s string) string { return strings.Replace(s, `"type":"None"`, `"type":"SystemAssigned"`, 1) }},
		{name: "busy", inventory: "busy"},
		{name: "unknown inventory", inventory: "unexpected"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, g, status, _ := testBackend(t, func(key string, s settings, _ *http.Request) (int, string) {
				switch key {
				case "GET " + s.path():
					if c.mutate == nil {
						return 200, actualJob(s)
					}
					return 200, c.mutate(actualJob(s))
				case "GET " + s.path() + "/executions":
					if c.inventory == "busy" {
						return 200, fmt.Sprintf(`{"value":[{"id":%q,"properties":{"status":"Processing"}}]}`, s.path()+"/executions/ci-runner-existing")
					}
					return 200, `{"value":[],"nextLink":"https://malicious.invalid"}`
				default:
					t.Fatalf("unexpected provider mutation: %s", key)
					return 500, ""
				}
			})
			req := model.AllocationRequest{JobTimeout: 5 * time.Minute}
			if c.alter != nil {
				c.alter(&req, &status)
			}
			_, err := b.Provision(context.Background(), req, status)
			if err == nil || len(g.calls) != 0 {
				t.Fatalf("failed guard: %v", err)
			}
		})
	}
}

func TestAmbiguousStartDoesNotRetryOrLeak(t *testing.T) {
	attempts := 0
	b, g, status, _ := testBackend(t, func(key string, s settings, _ *http.Request) (int, string) {
		switch key {
		case "GET " + s.path():
			return 200, actualJob(s)
		case "GET " + s.path() + "/executions":
			return 200, `{"value":[]}`
		case "POST " + s.path() + "/start":
			attempts++
			return 0, ""
		default:
			t.Fatal(key)
			return 500, ""
		}
	})
	req := model.AllocationRequest{JobTimeout: time.Minute}
	_, err := b.Provision(context.Background(), req, status)
	if err == nil || strings.Contains(err.Error(), "fixture-jit") {
		t.Fatalf("invalid redaction: %v", err)
	}
	_, err = b.Provision(context.Background(), req, status)
	if !errors.Is(err, backend.ErrBackendCapacityExhausted) || attempts != 1 || len(g.calls) != 2 || g.calls[1] != "delete:42" {
		t.Fatal(err, attempts, g.calls)
	}
}

func TestLROPinsAzureSubscriptionAndOperation(t *testing.T) {
	_, _, _, s := testBackend(t, func(string, settings, *http.Request) (int, string) { return 500, "" })
	good := armOrigin + "/subscriptions/" + s.subscriptionID + "/providers/Microsoft.App/locations/eastus/operationStatuses/a1?api-version=" + apiVersion
	if lroPath(good, s) == "" {
		t.Fatal("valid ARM LRO rejected")
	}
	for _, u := range []string{
		strings.Replace(good, "management.azure.com", "malicious.invalid", 1),
		strings.Replace(good, s.subscriptionID, "wrong", 1),
		strings.Replace(good, "Microsoft.App", "Microsoft.Storage", 1),
		armOrigin + s.path() + "/listSecrets",
	} {
		if lroPath(u, s) != "" {
			t.Fatalf("accepted unrelated LRO: %s", u)
		}
	}
}
