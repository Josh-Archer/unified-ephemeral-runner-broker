package externaldispatch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	metadataJITRunnerID  = "jit_runner_id"
	metadataRegistration = "runner_registration"

	registrationCleanupTimeout = 10 * time.Second

	// encodedFragment is the shortest run treated as part of a runner
	// configuration. Allocation ids and runner labels are shorter.
	encodedFragment = 48
)

// encodedRun matches base64 text, including URL or JSON escaped forms.
var encodedRun = regexp.MustCompile(`[A-Za-z0-9+/=_%\\-]{48,}`)

// Registrar registers and removes the runners of jit-mode backends. The
// broker's GitHub client implements it.
type Registrar interface {
	GenerateJITConfig(ctx context.Context, scope model.GitHubScope, runnerGroup, name string, labels []string) (github.JITConfig, error)
	DeleteRunner(ctx context.Context, scope model.GitHubScope, runnerID int64) error
}

// SetRegistrar supplies the client used when a pool sets registration: jit.
func (b *Backend) SetRegistrar(registrar Registrar) {
	b.registrar = registrar
}

// checkJITTransport refuses to send a runner configuration in clear text
// outside the host or the cluster.
func checkJITTransport(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("registration jit: dispatch_url is not a valid URL")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" {
		host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
		ip := net.ParseIP(host)
		if host == "localhost" || (ip != nil && ip.IsLoopback()) ||
			strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local") {
			return nil
		}
	}
	return fmt.Errorf("registration jit: dispatch_url must use https (got scheme %q)", parsed.Scheme)
}

// withoutRedirects keeps the request body from being replayed to another URL.
func withoutRedirects(client HTTPClient) HTTPClient {
	concrete, ok := client.(*http.Client)
	if !ok {
		return client
	}
	copied := *concrete
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

func redactEncoded(message string) string {
	return encodedRun.ReplaceAllString(message, "[redacted]")
}

// sharesFragment reports whether value repeats part of secret.
func sharesFragment(value, secret string) bool {
	if secret == "" {
		return false
	}
	if strings.Contains(value, secret) {
		return true
	}
	for start := 0; start+encodedFragment <= len(value); start++ {
		if strings.Contains(secret, value[start:start+encodedFragment]) {
			return true
		}
	}
	return false
}

// foldLabels drops labels that differ only by case, which GitHub treats as the
// same label and rejects in one registration.
func foldLabels(labels []string) []string {
	seen := make(map[string]struct{}, len(labels))
	result := make([]string, 0, len(labels))
	for _, label := range labels {
		key := strings.ToLower(label)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, label)
	}
	return result
}
