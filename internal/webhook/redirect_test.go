package webhook

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

// A receiver that answers 301/302/303 makes net/http replay the delivery as a
// bodiless GET. The dispatcher must not count that GET's 200 as a delivered
// event, and must not follow the redirect at all.
func TestDispatcherDoesNotFollowRedirectsAsDelivered(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var mu sync.Mutex
			var followed []string
			var origin atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/moved" {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					followed = append(followed, r.Method+" sig="+r.Header.Get(headerSignature)+" body="+string(body))
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
					return
				}
				origin.Add(1)
				http.Redirect(w, r, "/moved", code)
			}))
			defer server.Close()

			for _, client := range []HTTPClient{nil, server.Client()} {
				followed = nil
				origin.Store(0)
				d := New(model.WebhooksConfig{
					Enabled:     true,
					MaxAttempts: 3,
					Timeout:     time.Second,
					Endpoints: []model.WebhookEndpointConfig{{
						URL:           server.URL + "/hook",
						SigningSecret: "s",
					}},
				}, nil, client)
				d.sleep = func(time.Duration) {}
				err := d.deliverOnce(d.cfg.Endpoints[0], EventCompleted, "id", []byte(`{"x":1}`), time.Now())
				if err == nil {
					t.Fatalf("client=%T: redirect %d was reported as a successful delivery", client, code)
				}
				if isRetryable(err) {
					t.Fatalf("client=%T: redirect %d should be a permanent failure, got retryable %v", client, code, err)
				}
				mu.Lock()
				if len(followed) != 0 {
					t.Fatalf("client=%T: dispatcher followed redirect %d: %v", client, code, followed)
				}
				mu.Unlock()
				if origin.Load() != 1 {
					t.Fatalf("client=%T: origin hits = %d, want 1", client, origin.Load())
				}
			}
		})
	}
}

func TestNewDoesNotMutateInjectedClient(t *testing.T) {
	client := &http.Client{Timeout: time.Second}
	d := New(model.WebhooksConfig{Enabled: true}, nil, client)
	if client.CheckRedirect != nil {
		t.Fatal("New mutated the caller's http.Client")
	}
	got, ok := d.client.(*http.Client)
	if !ok || got == client || got.CheckRedirect == nil || got.Timeout != time.Second {
		t.Fatalf("dispatcher client = %#v, want a redirect-refusing copy with the same timeout", d.client)
	}
}
