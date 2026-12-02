// Package azurecontainerjobs provisions bounded, non-Docker, JIT-only Azure
// Container Apps job executions through Azure Resource Manager, without a queue
// or an always-running controller.
package azurecontainerjobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/runtime"
)

const (
	metaExecution  = "azure_job_execution_id"
	metaRunnerID   = "jit_runner_id"
	jobTimeout     = 600 * time.Second
	MaxJobDuration = 8 * time.Minute
)

var (
	repositoryName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)
	executionName  = regexp.MustCompile(`^[a-zA-Z0-9][-a-zA-Z0-9_.]{0,127}$`)
)

type Registrar interface {
	GenerateJITConfig(context.Context, model.GitHubScope, string, string, []string) (github.JITConfig, error)
	DeleteRunner(context.Context, model.GitHubScope, int64) error
}

type Backend struct {
	cfg       model.BrokerConfig
	secrets   runtime.SecretReader
	registrar Registrar

	client    *armClient
	mu        sync.Mutex
	admitting bool
	holdUntil time.Time
}

func New(cfg model.BrokerConfig, secrets runtime.SecretReader, registrar Registrar) *Backend {
	return &Backend{cfg: cfg, secrets: secrets, registrar: registrar, client: newARMClient()}
}

func (b *Backend) Name() model.BackendName { return model.BackendAzureContainerAppsJobs }

func (b *Backend) pool(name model.PoolName) (model.PoolConfig, model.BackendConfig, error) {
	for _, p := range b.cfg.Pools {
		if target, ok := p.Backends[b.Name()]; p.Name == name && ok && target.SecretRef != "" {
			return p, target, nil
		}
	}
	return model.PoolConfig{}, model.BackendConfig{}, errors.New("Azure Container Apps Jobs backend has no pool Secret")
}

func (b *Backend) settings(ctx context.Context, cfg model.BackendConfig) (settings, error) {
	if b.secrets == nil {
		return settings{}, errors.New("Azure Container Apps Jobs backend has no Secret reader")
	}
	data, err := b.secrets.ReadSecret(ctx, cfg.SecretRef)
	if err != nil {
		return settings{}, errors.New("cannot read Azure Container Apps Jobs Secret")
	}
	return parseSettings(data)
}

// Probe validates the live job shape without starting a replica or minting a JIT runner.
func (b *Backend) Probe(ctx context.Context, _ model.PoolConfig, cfg model.BackendConfig) error {
	s, err := b.settings(ctx, cfg)
	if err != nil {
		return err
	}
	return b.client.verifyJob(ctx, s)
}

func (b *Backend) Capacity(ctx context.Context) (backend.CapacityStatus, error) {
	for _, p := range b.cfg.Pools {
		cfg := p.Backends[b.Name()]
		if !cfg.Enabled {
			continue
		}
		b.mu.Lock()
		held := b.admitting || time.Now().Before(b.holdUntil)
		b.mu.Unlock()
		if held {
			return backend.CapacityStatus{MaxRunners: 1, PendingRunners: 1}, nil
		}
		s, err := b.settings(ctx, cfg)
		if err != nil {
			return backend.CapacityStatus{}, err
		}
		busy, err := b.client.busy(ctx, s)
		if err != nil {
			return backend.CapacityStatus{}, err
		}
		status := backend.CapacityStatus{MaxRunners: 1}
		if busy {
			status.ActiveRunners = 1
		}
		return status, nil
	}
	return backend.CapacityStatus{}, errors.New("Azure Container Apps Jobs backend disabled")
}

func (b *Backend) Provision(ctx context.Context, req model.AllocationRequest, allocation model.AllocationStatus) (backend.ProvisionedRunner, error) {
	var empty backend.ProvisionedRunner
	pool, cfg, err := b.pool(allocation.Pool)
	if err != nil {
		return empty, err
	}
	if !cfg.Enabled || cfg.Registration != model.RunnerRegistrationJIT || b.registrar == nil || cfg.MaxRunners != 1 {
		return empty, errors.New("Azure Container Apps Jobs backend requires explicit single-slot JIT configuration")
	}
	if req.JobTimeout <= 0 || req.JobTimeout > MaxJobDuration {
		return empty, errors.New("Azure Container Apps Jobs backend requires job timeout of at most eight minutes")
	}
	for _, c := range backend.NormalizeCapabilities(req.RequiredCapabilities) {
		if c != "shell" && c != backend.CapabilityOSLinux && c != backend.CapabilityArchAMD64 {
			return empty, errors.New("Azure Container Apps Jobs backend only supports trusted Linux x64 shell jobs")
		}
	}
	for _, l := range append(append([]string{}, pool.Labels...), allocation.RequestedLabels...) {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "docker", "dind", "root", "privileged", "arm", "arm64", "macos", "windows":
			return empty, errors.New("Azure Container Apps Jobs backend rejected a non-shell runner label")
		}
	}
	s, err := b.settings(ctx, cfg)
	if err != nil {
		return empty, err
	}
	repo := strings.ToLower(allocation.TargetRepository())
	if _, ok := s.trustedRepositories[repo]; !ok {
		return empty, errors.New("Azure Container Apps Jobs backend cannot serve this repository")
	}
	scope, err := b.cfg.GitHub.Scope.ForRepository(repo)
	if err != nil {
		return empty, err
	}

	b.mu.Lock()
	if b.admitting || time.Now().Before(b.holdUntil) {
		b.mu.Unlock()
		return empty, backend.ErrBackendCapacityExhausted
	}
	b.admitting = true
	b.mu.Unlock()
	defer func() { b.mu.Lock(); b.admitting = false; b.mu.Unlock() }()
	if err := b.client.verifyJob(ctx, s); err != nil {
		return empty, err
	}
	busy, err := b.client.busy(ctx, s)
	if err != nil {
		return empty, err
	}
	if busy {
		return empty, backend.ErrBackendCapacityExhausted
	}

	label := backend.DefaultRunnerLabel(b.Name(), allocation.ID)
	seen := map[string]bool{}
	labels := make([]string, 0, len(pool.Labels)+len(allocation.RequestedLabels)+1)
	for _, l := range append(append(append([]string{}, pool.Labels...), allocation.RequestedLabels...), label) {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	jit, err := b.registrar.GenerateJITConfig(ctx, scope, scope.RunnerGroup(pool.Name), label, labels)
	if err != nil {
		return empty, errors.New("Azure Container Apps Jobs could not register the JIT runner")
	}
	var accepted bool
	defer func() {
		if !accepted && jit.RunnerID > 0 {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = b.registrar.DeleteRunner(cleanup, scope, jit.RunnerID)
		}
	}()
	if jit.RunnerID <= 0 || strings.TrimSpace(jit.Encoded) == "" {
		return empty, errors.New("invalid GitHub JIT registration")
	}
	execution, uncertain, err := b.client.start(ctx, s, jit.Encoded)
	if err != nil {
		if uncertain {
			// ARM start is not idempotent. Never resubmit an ambiguous request.
			// The server-side 10-minute timeout still bounds an orphan.
			b.mu.Lock()
			b.holdUntil = time.Now().Add(jobTimeout)
			b.mu.Unlock()
		}
		return empty, err
	}
	accepted = true
	return backend.ProvisionedRunner{RunnerLabel: label, Metadata: backend.WithCapabilitiesMetadata(cfg, map[string]string{
		metaExecution: execution,
		metaRunnerID:  strconv.FormatInt(jit.RunnerID, 10),
	})}, nil
}

// Cleanup stops only the exact recorded execution, then removes its one-time
// runner registration. It never issues a job-wide or account-wide stop.
func (b *Backend) Cleanup(ctx context.Context, allocation model.AllocationStatus) error {
	var azureErr, githubErr error
	if id := allocation.Metadata[metaExecution]; id != "" {
		_, cfg, err := b.pool(allocation.Pool)
		if err != nil {
			azureErr = err
		} else {
			s, err := b.settings(ctx, cfg)
			if err == nil {
				err = b.client.stop(ctx, s, id)
			}
			azureErr = err
		}
	}
	if runnerID, err := strconv.ParseInt(allocation.Metadata[metaRunnerID], 10, 64); err == nil && runnerID > 0 && b.registrar != nil {
		scope, err := b.cfg.GitHub.Scope.ForRepository(allocation.TargetRepository())
		if err == nil {
			err = b.registrar.DeleteRunner(ctx, scope, runnerID)
		}
		var status *github.StatusError
		if err != nil && !(errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusUnprocessableEntity)) {
			githubErr = fmt.Errorf("remove Azure job JIT runner registration %d: failed", runnerID)
		}
	}
	return errors.Join(azureErr, githubErr)
}
