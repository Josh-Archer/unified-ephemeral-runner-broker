package gcpcloudbuild

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	exampleAttempt       = "11111111-1111-1111-1111-111111111111"
	exampleBuild         = "22222222-2222-2222-2222-222222222222"
	exampleProject       = "pilot-project"
	exampleWorkerSubject = "123456789012345678901"
	exampleWorkerEmail   = "pilot-runner@pilot-project.iam.gserviceaccount.com"
)

type fakeToken struct{}

func (fakeToken) Token(context.Context) (string, error) { return "fake-token", nil }

type fakeRoundtrip func(*http.Request) (*http.Response, error)

func (f fakeRoundtrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func reply(code int, s string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(s))}
}
func fixture(t *testing.T, f fakeRoundtrip) *lifecycle {
	t.Helper()
	l, err := newLifecycle(exampleProject, "us-central1", "example.test/runner@sha256:"+strings.Repeat("a", 64), exampleWorkerEmail, exampleWorkerSubject, fakeToken{}, f)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
func candidate() (Shape, AccountProof, time.Time) {
	start := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	now := start.Add(time.Hour)
	return Shape{MachineType: "E2_STANDARD_2", DiskGiB: 100, ExecutionTimeout: 90 * time.Second, QueueTTL: time.Minute, BilledPadding: time.Minute, DefaultPoolPinned: true, NoAncillaryChargesProven: true},
		AccountProof{BillingAccount: "billingAccounts/AAAAAA-AAAAAA-AAAAAA", WindowStartsAt: start, WindowEndsAt: start.AddDate(0, 1, 0), CheckedAt: now, OpeningAllowanceSeconds: 150, ExclusiveLaunchAndBudgetControl: true}, now
}
func responseBuild(status string) string {
	return `{"id":"` + exampleBuild + `","name":"projects/pilot-project/locations/us-central1/builds/` + exampleBuild + `","projectId":"pilot-project","status":"` + status + `","tags":["uecb-` + exampleAttempt + `"]}`
}

func TestLifecycleAmbiguousCreateNeverReplaysAndLookupRecovers(t *testing.T) {
	ctx := context.Background()
	s, p, now := candidate()
	creates, reads := 0, 0
	persisted := false
	l := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "cloudbuild.googleapis.com" || r.URL.Path != "/v1/projects/pilot-project/locations/us-central1/builds" || r.Header.Get("Authorization") != "Bearer fake-token" {
			t.Fatalf("wrong endpoint: %v", r)
		}
		if r.Method == http.MethodPost {
			creates++
			if !persisted || r.GetBody != nil {
				t.Fatalf("did not persist once / replay possible")
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			opt := body["options"].(map[string]any)
			if len(body) != 6 || opt["machineType"] != "E2_STANDARD_2" || opt["logging"] != "NONE" || opt["diskSizeGb"] != "100" ||
				body["queueTtl"] != "60s" || body["timeout"] != "90s" || !strings.HasSuffix(body["steps"].([]any)[0].(map[string]any)["name"].(string), strings.Repeat("a", 64)) {
				t.Fatalf("bad request = %#v", body)
			}
			return nil, errors.New("synthetic lost acknowledgement")
		}
		reads++
		return reply(200, `{"builds":[`+responseBuild("WORKING")+`]}`), nil
	})
	claim := func(_ context.Context, a string, h Hold, digest [32]byte) (time.Time, error) {
		if persisted {
			return time.Time{}, errUncertain
		}
		if a != exampleAttempt || h.BillableSeconds != 150 || digest == [32]byte{} {
			t.Fatalf("hold %+v", h)
		}
		persisted = true
		return now.Add(time.Minute), nil
	}
	for i := 0; i < 2; i++ {
		if _, err := l.submit(ctx, exampleAttempt, s, p, func() time.Time { return now }, claim); !errors.Is(err, errUncertain) {
			t.Fatal(err)
		}
	}
	b, err := l.find(ctx, exampleAttempt)
	if err != nil || b.ID != exampleBuild || creates != 1 || reads != 1 {
		t.Fatalf("%+v %v creates=%d reads=%d", b, err, creates, reads)
	}
}

func TestLifecycleRefusesExpiredClaimAndUnsafeScope(t *testing.T) {
	ctx := context.Background()
	s, p, now := candidate()
	l := fixture(t, func(*http.Request) (*http.Response, error) { t.Fatal("must not send"); return nil, nil })
	clock := func() time.Time { return now }
	claim := func(context.Context, string, Hold, [32]byte) (time.Time, error) {
		now = now.Add(6 * time.Minute)
		return now.Add(time.Minute), nil
	}
	if _, err := l.submit(ctx, exampleAttempt, s, p, clock, claim); !errors.Is(err, errUncertain) {
		t.Fatal(err)
	}
	if _, err := l.status(ctx, "../outside", exampleAttempt); err != ErrUnverified {
		t.Fatal(err)
	}
	if _, err := newLifecycle(exampleProject, "us-central1", "example.test/runner:latest", exampleWorkerEmail, exampleWorkerSubject, fakeToken{}, nil); err != ErrUnverified {
		t.Fatal(err)
	}
}

func TestLifecycleExactStatusAndCancelNoRedirect(t *testing.T) {
	ctx := context.Background()
	calls := 0
	l := fixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "cloudbuild.googleapis.com" {
			t.Fatal("redirect followed")
		}
		if calls == 1 && r.Method == http.MethodGet {
			return reply(200, responseBuild("WORKING")), nil
		}
		if calls == 2 && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":cancel") {
			res := reply(302, "")
			res.Header.Set("Location", "https://redirect.invalid")
			return res, nil
		}
		t.Fatalf("unexpected call %s %s", r.Method, r.URL)
		return nil, nil
	})
	if _, err := l.cancel(ctx, exampleBuild, exampleAttempt); !errors.Is(err, errUncertain) || calls != 2 {
		t.Fatalf("%v %d", err, calls)
	}
}

func TestLifecycleLookupRequiresUniqueCompleteMatch(t *testing.T) {
	for name, body := range map[string]string{
		"none":          `{"builds":[]}`,
		"duplicate":     `{"builds":[` + responseBuild("WORKING") + "," + responseBuild("QUEUED") + `]}`,
		"truncated":     `{"builds":[` + responseBuild("WORKING") + `],"nextPageToken":"again"}`,
		"wrong project": `{"builds":[` + strings.ReplaceAll(responseBuild("WORKING"), "pilot-project", "other-project") + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			l := fixture(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal("lookup sent a write")
				}
				return reply(200, body), nil
			})
			if _, err := l.find(context.Background(), exampleAttempt); !errors.Is(err, errUncertain) {
				t.Fatal(err)
			}
		})
	}
}

func TestLifecycleCancelNeverTrustsIncompleteOrTerminalResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		status, result string
		wantCalls      int
		wantError      bool
	}{
		"live cancel":                {"WORKING", responseBuild("CANCELLED"), 2, false},
		"incomplete acknowledgement": {"WORKING", `{"status":"CANCELLED"}`, 2, true},
		"already terminal":           {"SUCCESS", "", 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			l := fixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				switch r.Method {
				case http.MethodGet:
					return reply(200, responseBuild(tc.status)), nil
				case http.MethodPost:
					return reply(200, tc.result), nil
				default:
					t.Fatal(r.Method)
					return nil, nil
				}
			})
			b, err := l.cancel(context.Background(), exampleBuild, exampleAttempt)
			if calls != tc.wantCalls || (err != nil) != tc.wantError || (err == nil && !b.terminal()) {
				t.Fatalf("calls=%d response=%+v error=%v", calls, b, err)
			}
		})
	}
}
