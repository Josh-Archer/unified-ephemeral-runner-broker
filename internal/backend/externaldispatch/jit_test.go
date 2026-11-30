package externaldispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

var testJIT = strings.Repeat("ZmFrZS1qaXQtY29uZmln", 8)

type fakeRegistrar struct {
	scope       model.GitHubScope
	name        string
	labels      []string
	generated   int
	deleted     []int64
	generateErr error
	deleteErr   error
}

func (f *fakeRegistrar) GenerateJITConfig(_ context.Context, scope model.GitHubScope, _, name string, labels []string) (github.JITConfig, error) {
	f.generated++
	f.scope, f.name, f.labels = scope, name, labels
	if f.generateErr != nil {
		return github.JITConfig{}, f.generateErr
	}
	return github.JITConfig{RunnerID: 4242, Encoded: testJIT}, nil
}

func (f *fakeRegistrar) DeleteRunner(ctx context.Context, _ model.GitHubScope, runnerID int64) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.deleted = append(f.deleted, runnerID)
	return f.deleteErr
}

func jitBackend(t *testing.T, mode string, secret map[string]string, registrar Registrar) *Backend {
	t.Helper()
	cfg := newRepoScopedConfig()
	for index := range cfg.Pools {
		if target, ok := cfg.Pools[index].Backends[model.BackendCodeBuild]; ok && cfg.Pools[index].Name == model.PoolLite {
			target.Registration = mode
			cfg.Pools[index].Backends[model.BackendCodeBuild] = target
		}
	}
	dispatcher := New(model.BackendCodeBuild, cfg, staticSecrets{"uecb-codebuild": secret})
	if registrar != nil {
		dispatcher.SetRegistrar(registrar)
	}
	return dispatcher
}

func provisionLite(ctx context.Context, dispatcher *Backend) (backend.ProvisionedRunner, error) {
	return dispatcher.Provision(ctx,
		model.AllocationRequest{Pool: model.PoolLite, JobTimeout: time.Minute},
		model.AllocationStatus{ID: "abc123", Pool: model.PoolLite, RequestedLabels: []string{"Linux", "custom"}},
	)
}

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func TestJITProvisionSendsConfigAndKeepsItOutOfMetadata(t *testing.T) {
	var sent dispatchRequest
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_ = json.NewEncoder(w).Encode(dispatchResponse{
			RunnerLabel: "launcher-chosen-label",
			Metadata: map[string]string{
				"provider":           "codebuild",
				"echo":               "config=" + testJIT[:60],
				metadataJITRunnerID:  "1",
				metadataRegistration: "launcher",
			},
			StatusURL:  "https://example.invalid/status?c=" + testJIT,
			DetailsURL: "https://example.invalid/details",
		})
	})
	registrar := &fakeRegistrar{}

	provisioned, err := provisionLite(context.Background(), jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: url}, registrar))
	if err != nil {
		t.Fatalf("provision: %v", err)
	}

	if sent.JITConfig != testJIT {
		t.Fatalf("jit_config = %q", sent.JITConfig)
	}
	if registrar.name != "uecb-codebuild-abc123" || sent.RunnerName != registrar.name || provisioned.RunnerLabel != registrar.name {
		t.Fatalf("runner name %q, sent %q, provisioned %q", registrar.name, sent.RunnerName, provisioned.RunnerLabel)
	}
	if !reflect.DeepEqual(registrar.labels, sent.RunnerLabels) {
		t.Fatalf("registered labels %v differ from dispatched %v", registrar.labels, sent.RunnerLabels)
	}
	seen := map[string]bool{}
	for _, label := range registrar.labels {
		if seen[strings.ToLower(label)] {
			t.Fatalf("duplicate label in %v", registrar.labels)
		}
		seen[strings.ToLower(label)] = true
	}
	if provisioned.Metadata[metadataJITRunnerID] != "4242" || provisioned.Metadata[metadataRegistration] != model.RunnerRegistrationJIT {
		t.Fatalf("registration metadata = %v", provisioned.Metadata)
	}
	if provisioned.Metadata["provider"] != "codebuild" || provisioned.Metadata["details_url"] == "" {
		t.Fatalf("launcher metadata dropped: %v", provisioned.Metadata)
	}
	for key, value := range provisioned.Metadata {
		if strings.Contains(value, testJIT[:48]) {
			t.Fatalf("metadata %s repeats the jit config", key)
		}
	}
	if len(registrar.deleted) != 0 {
		t.Fatalf("deleted %v after a successful dispatch", registrar.deleted)
	}
}

func TestJITProvisionRemovesRegistrationAndRedactsErrors(t *testing.T) {
	for name, status := range map[string]int{"server error": 500, "capacity": 409, "bad response": 200} {
		t.Run(name, func(t *testing.T) {
			url := serve(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.WriteHeader(status)
				_, _ = w.Write(body[:len(body)-1])
			})
			registrar := &fakeRegistrar{}

			_, err := provisionLite(context.Background(), jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: url}, registrar))
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), testJIT[:48]) {
				t.Fatalf("error repeats the jit config: %v", err)
			}
			if !reflect.DeepEqual(registrar.deleted, []int64{4242}) {
				t.Fatalf("deleted = %v", registrar.deleted)
			}
		})
	}
}

func TestJITProvisionRemovesRegistrationWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	url := serve(t, func(http.ResponseWriter, *http.Request) {
		cancel()
		time.Sleep(50 * time.Millisecond)
	})
	registrar := &fakeRegistrar{}

	if _, err := provisionLite(ctx, jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: url}, registrar)); err == nil {
		t.Fatal("expected an error")
	}
	if !reflect.DeepEqual(registrar.deleted, []int64{4242}) {
		t.Fatalf("deleted = %v", registrar.deleted)
	}
}

func TestJITProvisionDoesNotFollowRedirects(t *testing.T) {
	followed := false
	target := serve(t, func(http.ResponseWriter, *http.Request) { followed = true })
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})
	registrar := &fakeRegistrar{}

	if _, err := provisionLite(context.Background(), jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: url}, registrar)); err == nil {
		t.Fatal("expected a redirect to fail the dispatch")
	}
	if followed {
		t.Fatal("jit config was sent to the redirect target")
	}
}

func TestJITProvisionFailsClosed(t *testing.T) {
	tests := map[string]struct {
		url       string
		registrar *fakeRegistrar
	}{
		"clear text dispatch url": {url: "http://controller.example.invalid/dispatch", registrar: &fakeRegistrar{}},
		"no github client":        {url: "https://controller.example.invalid/dispatch"},
		"registration fails": {url: "https://controller.example.invalid/dispatch",
			registrar: &fakeRegistrar{generateErr: github.ErrJITRegistrationDeferred}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var registrar Registrar
			if test.registrar != nil {
				registrar = test.registrar
			}
			dispatcher := jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: test.url}, registrar)
			dispatcher.client = clientFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("must not dispatch")
				return nil, nil
			})

			_, err := provisionLite(context.Background(), dispatcher)
			if err == nil {
				t.Fatal("expected an error")
			}
			if name == "registration fails" && !errors.Is(err, github.ErrJITRegistrationDeferred) {
				t.Fatalf("registration error not wrapped: %v", err)
			}
			if name == "clear text dispatch url" && test.registrar.generated != 0 {
				t.Fatal("registered a runner it could not deliver")
			}
		})
	}
}

type clientFunc func(*http.Request) (*http.Response, error)

func (f clientFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestCheckJITTransport(t *testing.T) {
	for raw, allowed := range map[string]bool{
		"https://controller.example.invalid/dispatch":     true,
		"http://127.0.0.1:8080/dispatch":                  true,
		"http://[::1]:8080/dispatch":                      true,
		"http://localhost/dispatch":                       true,
		"http://launcher.runners.svc:8080/dispatch":       true,
		"http://launcher.runners.svc.cluster.local/x":     true,
		"http://controller.example.invalid/dispatch":      false,
		"http://localhost.example.invalid/dispatch":       false,
		"http://svc.cluster.local.example.invalid/x":      false,
		"ftp://controller.example.invalid/dispatch":       false,
		"controller.example.invalid/dispatch?x=localhost": false,
	} {
		if got := checkJITTransport(raw) == nil; got != allowed {
			t.Errorf("checkJITTransport(%q) allowed = %v, want %v", raw, got, allowed)
		}
	}
}

func TestLauncherRegistrationSendsNoJITConfig(t *testing.T) {
	var raw []byte
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"metadata":{"jit_runner_id":"7","runner_registration":"jit"}}`))
	})
	for _, mode := range []string{"", model.RunnerRegistrationLauncher} {
		registrar := &fakeRegistrar{}

		provisioned, err := provisionLite(context.Background(), jitBackend(t, mode, map[string]string{secretKeyDispatchURL: url}, registrar))
		if err != nil {
			t.Fatalf("provision: %v", err)
		}
		if registrar.generated != 0 || strings.Contains(string(raw), "jit_config") {
			t.Fatalf("mode %q registered a runner", mode)
		}
		if provisioned.Metadata[metadataJITRunnerID] != "" || provisioned.Metadata[metadataRegistration] != "" {
			t.Fatalf("launcher claimed a broker registration: %v", provisioned.Metadata)
		}
	}
}

func TestCleanupDeletesBrokerRegistration(t *testing.T) {
	status := model.AllocationStatus{ID: "abc123", Pool: model.PoolLite, Metadata: map[string]string{metadataJITRunnerID: "4242"}}
	tests := map[string]struct {
		deleteErr error
		wantErr   bool
	}{
		"deleted":      {},
		"running job":  {deleteErr: &github.StatusError{Code: http.StatusUnprocessableEntity}},
		"github error": {deleteErr: &github.StatusError{Code: http.StatusInternalServerError}, wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			registrar := &fakeRegistrar{deleteErr: test.deleteErr}
			// No cleanup_url: the registration is still the broker's to remove.
			dispatcher := jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyDispatchURL: "https://example.invalid"}, registrar)

			err := dispatcher.Cleanup(context.Background(), status)

			if (err != nil) != test.wantErr {
				t.Fatalf("cleanup error = %v", err)
			}
			if !reflect.DeepEqual(registrar.deleted, []int64{4242}) {
				t.Fatalf("deleted = %v", registrar.deleted)
			}
		})
	}

	t.Run("provider cleanup failure still deletes", func(t *testing.T) {
		url := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
		registrar := &fakeRegistrar{}
		dispatcher := jitBackend(t, model.RunnerRegistrationJIT, map[string]string{secretKeyCleanupURL: url}, registrar)

		if err := dispatcher.Cleanup(context.Background(), status); err == nil {
			t.Fatal("expected the provider error")
		}
		if len(registrar.deleted) != 1 {
			t.Fatalf("deleted = %v", registrar.deleted)
		}
	})
}
