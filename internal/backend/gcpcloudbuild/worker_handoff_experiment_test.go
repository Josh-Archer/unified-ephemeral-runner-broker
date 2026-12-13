package gcpcloudbuild

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
)

const (
	fixturePath      = "/register-fixture"
	fixtureAssertion = "synthetic-only-attempt-assertion"
	fixtureReceipt   = "synthetic-jit-fixture-not-a-credential"
)

// This is a test-only boundary. It never sends or accepts a GitHub
// registration credential and cannot be wired into a production HTTP server.
func TestCloudBuildSyntheticWorkerHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	shape, account, now := candidate()
	buildName := "projects/pilot-project/locations/us-central1/builds/" + exampleBuild
	binding := workerBinding{
		Hold: store.CloudBuildHold{Attempt: exampleAttempt, Account: account.BillingAccount,
			WindowID: "fixture", BillableSeconds: 150, QueueSeconds: 60},
		BuildID: exampleBuild, WorkerSubject: exampleWorkerSubject, WorkerIdentity: exampleWorkerEmail,
	}

	var submitted map[string]any
	submitter := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&submitted) != nil {
			t.Fatal("invalid synthetic submit")
		}
		return reply(200, `{"metadata":{"build":`+responseBuild("QUEUED")+`}}`), nil
	})
	if _, err := submitter.submit(ctx, exampleAttempt, shape, account, func() time.Time { return now },
		func(_ context.Context, _ string, _ Hold, digest [32]byte) (time.Time, error) {
			binding.Hold.RequestSHA = digest
			return now.Add(time.Minute), nil
		}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(responseBuild("WORKING")), &submitted); err != nil {
		t.Fatal(err)
	}
	readback, err := json.Marshal(submitted)
	if err != nil {
		t.Fatal(err)
	}

	var providerReads, successfulClaims atomic.Int32
	provider := fixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/"+buildName {
			t.Error("unexpected fake provider call")
			return nil, ErrUnverified
		}
		providerReads.Add(1)
		return reply(200, string(readback)), nil
	})
	gate := workerGate{client: provider, now: func() time.Time { return now },
		verifier: testWorkerVerifier(func(_ context.Context, assertion, audience string) (workerEvidence, error) {
			if assertion != fixtureAssertion || audience != workerAudience(buildName, exampleAttempt) {
				return workerEvidence{}, ErrUnverified
			}
			return workerEvidence{Audience: audience, WorkerSubject: exampleWorkerSubject,
				WorkerIdentity: exampleWorkerEmail, BuildName: buildName, Attempt: exampleAttempt,
				Issued: now.Add(-time.Second), Expires: now.Add(time.Minute)}, nil
		}),
		claims: testWorkerClaims(func(_ context.Context, claim store.CloudBuildWorkerClaim) error {
			if claim.Hold != binding.Hold || claim.BuildName != buildName ||
				!successfulClaims.CompareAndSwap(0, 1) {
				return store.ErrCloudBuildClaimed
			}
			return nil
		}),
	}
	dir := t.TempDir()
	// A long TMPDIR can exceed the Unix socket path limit. Both the
	// listener and the local child resolve this name inside the fixture.
	t.Chdir(dir)
	const socketPath = "r.sock"
	socket, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.Path != fixturePath || r.URL.RawQuery != "" || r.ContentLength != 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assertion, present := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !present || gate.claim(r.Context(), binding, assertion) != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, fixtureReceipt)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(socket) }()
	defer func() {
		_ = server.Close()
		<-done
	}()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run", "^TestCloudBuildSyntheticWorkerProcess$"}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = []string{"UECB_GCB_FIXTURE_SOCKET=" + socketPath}
	if imageID := os.Getenv("UECB_GCB_FIXTURE_DOCKER_IMAGE"); imageID != "" {
		// Explicit immutable image ID, preloaded only; no remote pulls.
		if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(imageID) {
			t.Fatal("expected exact local image ID")
		}
		dockerArgs := []string{"run", "--rm", "--pull=never", "--network=none", "--read-only",
			"--cap-drop=ALL", "--security-opt", "no-new-privileges",
			"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
			"--mount", "type=bind,src=" + exe + ",dst=/probe,readonly",
			"--mount", "type=bind,src=" + dir + ",dst=/handoff,readonly",
			"--env", "UECB_GCB_FIXTURE_SOCKET=/handoff/r.sock", "--entrypoint", "/probe", imageID}
		cmd = exec.CommandContext(ctx, "docker", append(dockerArgs, args...)...)
	}
	if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "PASS") {
		t.Fatalf("synthetic worker execution failed (%v): %s", err, output)
	}
	if successfulClaims.Load() != 1 || providerReads.Load() != 2 {
		t.Fatalf("claims=%d reads=%d", successfulClaims.Load(), providerReads.Load())
	}
}

func TestCloudBuildSyntheticWorkerProcess(t *testing.T) {
	socketPath := os.Getenv("UECB_GCB_FIXTURE_SOCKET")
	if socketPath == "" {
		t.Skip("launched as an isolated synthetic worker")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, step := range []struct {
		proof   string
		code    int
		receipt string
	}{
		{"wrong", http.StatusForbidden, ""},
		{fixtureAssertion, http.StatusOK, fixtureReceipt},
		{fixtureAssertion, http.StatusForbidden, ""},
	} {
		req, err := http.NewRequest(http.MethodPost, "http://fixture.invalid"+fixturePath, nil)
		if err != nil {
			t.Fatal("cannot construct fixture request")
		}
		req.Header.Set("Authorization", "Bearer "+step.proof)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal("synthetic handoff unavailable")
		}
		content, readErr := io.ReadAll(io.LimitReader(resp.Body, 256))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != step.code || string(content) != step.receipt ||
			resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("wrong synthetic handoff result")
		}
	}
}
