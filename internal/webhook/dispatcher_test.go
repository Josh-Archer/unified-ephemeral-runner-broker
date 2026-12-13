package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type mapSecrets map[string]map[string]string

func (m mapSecrets) ReadSecret(_ context.Context, name string) (map[string]string, error) {
	data, ok := m[name]
	if !ok {
		return nil, context.Canceled
	}
	return data, nil
}

func TestDispatcherDeliversSignedReadyEvent(t *testing.T) {
	var gotBody []byte
	var gotHeaders http.Header
	var mu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = body
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	secret := "test-signing-secret"
	d := New(model.WebhooksConfig{
		Enabled:     true,
		MaxAttempts: 1,
		Timeout:     time.Second,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:           server.URL,
			SigningSecret: secret,
		}},
	}, nil, server.Client())
	d.sleep = func(time.Duration) {}

	status := model.AllocationStatus{
		ID:              "alloc-1",
		Pool:            model.PoolFull,
		SelectedBackend: model.BackendARC,
		State:           model.StateReady,
		RunnerLabel:     "runner-1",
	}
	d.Notify(status)
	d.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(gotBody) == 0 {
		t.Fatal("expected webhook body")
	}
	if gotHeaders.Get(headerEvent) != "allocation.ready" {
		t.Fatalf("event header = %q", gotHeaders.Get(headerEvent))
	}
	if gotHeaders.Get(headerDelivery) == "" {
		t.Fatal("expected delivery id header")
	}
	if !VerifySignature(secret, gotHeaders.Get(headerSignature), gotBody) {
		t.Fatalf("signature mismatch: %q", gotHeaders.Get(headerSignature))
	}

	var envelope Envelope
	if err := json.Unmarshal(gotBody, &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if envelope.Event != "allocation.ready" {
		t.Fatalf("envelope event = %q", envelope.Event)
	}
	if envelope.Allocation.ID != "alloc-1" {
		t.Fatalf("allocation id = %q", envelope.Allocation.ID)
	}
}

func TestDispatcherDeliversQuarantinedEvent(t *testing.T) {
	var gotEvent string
	var gotEnvelope Envelope
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEvent = r.Header.Get(headerEvent)
		if err := json.NewDecoder(r.Body).Decode(&gotEnvelope); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	d := New(model.WebhooksConfig{
		Enabled:     true,
		MaxAttempts: 1,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:           server.URL,
			SigningSecret: "test-signing-secret",
			Events:        []string{"quarantined"},
		}},
	}, nil, server.Client())
	d.Notify(model.AllocationStatus{ID: "alloc-quarantined", State: model.StateQuarantined})
	d.Wait()

	if gotEvent != "allocation.quarantined" {
		t.Fatalf("event header = %q", gotEvent)
	}
	if gotEnvelope.Event != "allocation.quarantined" {
		t.Fatalf("envelope event = %q", gotEnvelope.Event)
	}
	if gotEnvelope.Allocation.ID != "alloc-quarantined" {
		t.Fatalf("allocation id = %q", gotEnvelope.Allocation.ID)
	}
}

func TestDispatcherFiltersEvents(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	d := New(model.WebhooksConfig{
		Enabled:     true,
		MaxAttempts: 1,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:           server.URL,
			SigningSecret: "s",
			Events:        []string{"completed", "failed"},
		}},
	}, nil, server.Client())
	d.sleep = func(time.Duration) {}

	d.Notify(model.AllocationStatus{ID: "a", State: model.StateReady})
	d.Wait()
	if hits.Load() != 0 {
		t.Fatalf("ready should be filtered, hits=%d", hits.Load())
	}

	d.Notify(model.AllocationStatus{ID: "a", State: model.StateCompleted})
	d.Wait()
	if hits.Load() != 1 {
		t.Fatalf("completed should deliver, hits=%d", hits.Load())
	}
}

func TestDispatcherRetriesThenSucceeds(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	d := New(model.WebhooksConfig{
		Enabled:        true,
		MaxAttempts:    3,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:           server.URL,
			SigningSecret: "s",
		}},
	}, nil, server.Client())
	d.sleep = func(time.Duration) {}

	d.Notify(model.AllocationStatus{ID: "a", State: model.StateFailed})
	d.Wait()
	if hits.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", hits.Load())
	}
}

func TestDispatcherDoesNotRetryPermanentErrors(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	d := New(model.WebhooksConfig{
		Enabled:     true,
		MaxAttempts: 5,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:           server.URL,
			SigningSecret: "s",
		}},
	}, nil, server.Client())
	d.sleep = func(time.Duration) {}

	d.Notify(model.AllocationStatus{ID: "a", State: model.StateCanceled})
	d.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected single attempt for 403, got %d", hits.Load())
	}
}

func TestDispatcherResolvesSecretRef(t *testing.T) {
	var verified atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if VerifySignature("from-k8s", r.Header.Get(headerSignature), body) {
			verified.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	secrets := mapSecrets{
		"uecb-webhook": {"signing_secret": "from-k8s"},
	}
	d := New(model.WebhooksConfig{
		Enabled:     true,
		MaxAttempts: 1,
		Endpoints: []model.WebhookEndpointConfig{{
			URL:              server.URL,
			SigningSecretRef: "uecb-webhook",
		}},
	}, secrets, server.Client())
	d.sleep = func(time.Duration) {}

	d.Notify(model.AllocationStatus{ID: "a", State: model.StateExpired})
	d.Wait()
	if !verified.Load() {
		t.Fatal("expected signature using secret from secretRef")
	}
}

func TestEventName(t *testing.T) {
	if EventName(model.StateReady) != EventReady {
		t.Fatal("ready")
	}
	if EventName(model.StatePending) != "" {
		t.Fatal("pending should not be webhooked")
	}
	if EventName(model.StateQuarantined) != EventQuarantined {
		t.Fatalf("quarantined event = %q", EventName(model.StateQuarantined))
	}
}

type flakySecrets struct {
	fails int
	calls int
	data  map[string]string
}

func (f *flakySecrets) ReadSecret(context.Context, string) (map[string]string, error) {
	f.calls++
	if f.calls <= f.fails {
		return nil, errors.New("kube api unavailable")
	}
	return f.data, nil
}

func retryServer(t *testing.T, hits *atomic.Int32, h func(w http.ResponseWriter, n int32)) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(w, hits.Add(1))
	}))
	t.Cleanup(s.Close)
	return s
}

func TestDispatcherRetriesTransientSecretReadFailure(t *testing.T) {
	var hits atomic.Int32
	server := retryServer(t, &hits, func(w http.ResponseWriter, _ int32) { w.WriteHeader(200) })
	secrets := &flakySecrets{fails: 2, data: map[string]string{"signing_secret": "k"}}
	d := New(model.WebhooksConfig{
		Enabled: true, MaxAttempts: 3,
		Endpoints: []model.WebhookEndpointConfig{{URL: server.URL, SigningSecretRef: "ref"}},
	}, secrets, server.Client())
	d.sleep = func(time.Duration) {}
	d.Notify(model.AllocationStatus{ID: "a", State: model.StateReady})
	d.Wait()
	if secrets.calls != 3 || hits.Load() != 1 {
		t.Fatalf("secret reads=%d deliveries=%d, want 3 and 1", secrets.calls, hits.Load())
	}
}

func TestDispatcherDoesNotRetryMissingSecretKey(t *testing.T) {
	var hits atomic.Int32
	server := retryServer(t, &hits, func(w http.ResponseWriter, _ int32) { w.WriteHeader(200) })
	secrets := &flakySecrets{data: map[string]string{"other": "x"}}
	d := New(model.WebhooksConfig{
		Enabled: true, MaxAttempts: 5,
		Endpoints: []model.WebhookEndpointConfig{{URL: server.URL, SigningSecretRef: "ref"}},
	}, secrets, server.Client())
	d.sleep = func(time.Duration) {}
	d.Notify(model.AllocationStatus{ID: "a", State: model.StateReady})
	d.Wait()
	if secrets.calls != 1 || hits.Load() != 0 {
		t.Fatalf("secret reads=%d deliveries=%d, want 1 and 0", secrets.calls, hits.Load())
	}
}

func TestDispatcherHonorsRetryAfterBoundedByMaxBackoff(t *testing.T) {
	var hits atomic.Int32
	server := retryServer(t, &hits, func(w http.ResponseWriter, n int32) {
		switch n {
		case 1:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(200)
		}
	})
	d := New(model.WebhooksConfig{
		Enabled: true, MaxAttempts: 3,
		InitialBackoff: 10 * time.Millisecond, MaxBackoff: 5 * time.Second,
		Endpoints: []model.WebhookEndpointConfig{{URL: server.URL, SigningSecret: "s"}},
	}, nil, server.Client())
	var mu sync.Mutex
	var sleeps []time.Duration
	d.sleep = func(x time.Duration) { mu.Lock(); sleeps = append(sleeps, x); mu.Unlock() }
	d.Notify(model.AllocationStatus{ID: "a", State: model.StateFailed})
	d.Wait()
	if len(sleeps) != 2 || sleeps[0] != 2*time.Second || sleeps[1] != 5*time.Second {
		t.Fatalf("sleeps = %v, want [2s 5s]", sleeps)
	}
}

func TestDispatcherBackoffDoublesAndCapsThenExhausts(t *testing.T) {
	var hits atomic.Int32
	server := retryServer(t, &hits, func(w http.ResponseWriter, _ int32) { w.WriteHeader(500) })
	d := New(model.WebhooksConfig{
		Enabled: true, MaxAttempts: 5,
		InitialBackoff: time.Second, MaxBackoff: 3 * time.Second,
		Endpoints: []model.WebhookEndpointConfig{{URL: server.URL, SigningSecret: "s"}},
	}, nil, server.Client())
	var sleeps []time.Duration
	d.sleep = func(x time.Duration) { sleeps = append(sleeps, x) }
	d.Notify(model.AllocationStatus{ID: "a", State: model.StateFailed})
	d.Wait()
	want := []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}
	if hits.Load() != 5 || len(sleeps) != 4 {
		t.Fatalf("hits=%d sleeps=%v", hits.Load(), sleeps)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("sleeps=%v want %v", sleeps, want)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"": 0, "abc": 0, "-5": 0, "7": 7 * time.Second,
		now.Add(30 * time.Second).Format(http.TimeFormat): 30 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):       0,
	}
	for in, want := range cases {
		if got := parseRetryAfter(in, now); got != want {
			t.Errorf("parseRetryAfter(%q)=%v want %v", in, got, want)
		}
	}
}
