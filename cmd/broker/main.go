package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/api"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	arcbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/arc"
	azurejobsbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/azurecontainerjobs"
	azurebackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/azurefunctions"
	azurevmbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/azurevm"
	cloudbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/cloudrun"
	codebuildbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/codebuild"
	desktopbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/desktop"
	ec2backend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/ec2"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/externaldispatch"
	gcebackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/gce"
	kubernetesbackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/kubernetes"
	lambdabackend "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend/lambda"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/capacity"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/config"
	githubapi "github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/github"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/overflow"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/runtime"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/telemetry"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/webhook"
)

func main() {
	cfg, disabled, err := loadBrokerConfig(os.Getenv("UECB_CONFIG_PATH"))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	logDisabledPools(cfg, disabled)

	shutdownTracing, err := telemetry.Setup(context.Background())
	if err != nil {
		log.Fatalf("configure tracing: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(ctx); err != nil {
			log.Printf("otel shutdown: %v", err)
		}
	}()

	if err := config.ValidateReplicaSafety(cfg, expectedReplicasFromEnv()); err != nil {
		log.Fatalf("replica safety: %v", err)
	}

	secretReader, err := runtime.NewSecretReaderFromEnv()
	if err != nil {
		log.Fatalf("configure kubernetes secret reader: %v", err)
	}

	kubeAPI, err := runtime.NewKubernetesAPIFromEnv()
	if err != nil {
		log.Fatalf("configure kubernetes api client: %v", err)
	}
	var runnerPods kubernetesbackend.API
	if kubeAPI != nil {
		runnerPods = kubeAPI
	}

	// The broker's own GitHub client: registers kubernetes-backend runners and
	// checks webhook jobs. Its token never leaves the broker. AuthFromSecret
	// mints a GitHub App installation token when a private key is present
	// with app/installation IDs from config or the secret; otherwise it uses
	// github_token.
	auth := cfg.GitHub.Auth
	githubClient := githubapi.NewClientWithSource(
		githubapi.AuthFromSecret(secretReader, auth.SecretRef, auth.Mode, auth.AppID.String(), auth.InstallationID.String()),
		nil,
	)

	registry, desktopBackend := buildRegistry(cfg, secretReader, runnerPods, githubClient)
	healthChecker, err := runtime.NewSecretRefCheckerFromEnv(cfg)
	if err != nil {
		log.Fatalf("configure runtime dependencies: %v", err)
	}

	stateStore, err := openStateStore(cfg)
	if err != nil {
		log.Fatalf("state store: %v", err)
	}
	service := api.NewServiceWithStore(cfg, registry, healthChecker.Check, stateStore)
	service.SetDisabledPools(disabledPoolsForAPI(disabled))
	wireDesktopActiveCounter(desktopBackend, service.Store())
	if cfg.Broker.Webhooks.Enabled {
		service.SetLifecycleNotifier(webhook.New(cfg.Broker.Webhooks, secretReader, nil))
		log.Printf("allocation lifecycle webhooks enabled endpoints=%d", len(cfg.Broker.Webhooks.Endpoints))
	}
	var tierManager *tier.Manager
	if cfg.Broker.TierRouting.Enabled {
		tierManager = tier.NewManager()
		service.SetTierManager(tierManager)
		refresher := tier.NewConfigRefresher(cfg, secretReader)
		service.SetFreshPressureCheck(refresher.CheckFreshPressure)
		if cfg.Broker.TierRouting.RefreshOnStartup {
			decisions, err := refresher.Refresh(context.Background())
			if err != nil {
				log.Printf("initial tier refresh failed: %v", err)
			}
			for _, decision := range decisions {
				tierManager.SetDecision(decision)
			}
		}
		tier.StartRefreshLoop(context.Background(), tierManager, refresher, cfg.Broker.TierRouting.RefreshInterval)
	}

	var capacityManager *capacity.Manager
	if cfg.Broker.LiveCapacity.Enabled {
		capacityManager = capacity.NewManager()
		service.SetCapacityManager(capacityManager)
		reporter := capacity.RegistryReporter{Registry: registry}
		probeTimeout := cfg.Broker.LiveCapacity.ProbeTimeout
		if probeTimeout <= 0 {
			probeTimeout = 2 * time.Second
		}
		if cfg.Broker.LiveCapacity.RefreshOnStartup {
			ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
			capacity.Refresh(ctx, capacityManager, reporter, cfg, time.Now().UTC())
			cancel()
		}
		capacity.StartRefreshLoop(context.Background(), capacityManager, reporter, cfg, cfg.Broker.LiveCapacity.RefreshInterval)
	}
	server := api.NewServerWithPolicy(
		service,
		[]string{model.DefaultGitHubOIDCIssuer},
		cfg.Broker.API.OIDCAudience,
		cfg.Broker.AllowUnauthenticated,
		cfg.Broker.API.OIDCPolicy,
	)
	if len(cfg.Broker.API.OIDCIssuers) > 0 {
		if err := server.SetOIDCIssuers(cfg.Broker.API.OIDCIssuers); err != nil {
			log.Fatalf("configure oidc issuers: %v", err)
		}
	}

	// ctx is the server lifetime context; it is cancelled on SIGINT/SIGTERM
	// so background loops such as the queued-job reconciler stop on shutdown.
	ctx, cancelServer := context.WithCancel(context.Background())
	defer cancelServer()
	identity := leaderIdentity(cfg.Broker.HA.Identity)
	leaseTTL := cfg.Broker.HA.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = 15 * time.Second
	}
	elector := store.AsLeaderElector(service.Store())
	useLeaderElection := config.HAEnabled(cfg.Broker)

	if webhookPoolsConfigured(cfg) {
		readBranch := githubClient.GetWorkflowBranch
		if verifier := cfg.GitHub.BranchVerifier; verifier != nil {
			if strings.TrimSpace(verifier.SecretRef) == strings.TrimSpace(auth.SecretRef) {
				log.Fatal("branchVerifier must use a separate GitHub App secret")
			}
			readBranch, err = githubapi.NewBranchVerifier(secretReader, verifier.SecretRef, verifier.Repositories)
			if err != nil {
				log.Fatalf("configure GitHub branch verifier: %v", err)
			}
		}
		server.SetGitHubWebhook(api.GitHubWebhookOptions{
			WorkflowRun:    githubClient.GetWorkflowRun,
			WorkflowBranch: readBranch,
			WorkflowJobs:   githubClient,
			RejectForks:    cfg.GitHub.Scope.IsPerRepository() && !cfg.Broker.GitHubWebhook.AllowForkPullRequests,
			AllowedActors:  cfg.Broker.GitHubWebhook.AllowedActors,
			Secret:         api.GitHubWebhookSecretFunc(cfg.Broker.GitHubWebhook, secretReader.ReadSecret),
			Inbox:          store.AsWebhookInbox(service.Store()),
			IsLeader: func(ctx context.Context) (bool, error) {
				if !useLeaderElection {
					return true, nil
				}
				return elector.TryAcquireLeadership(ctx, store.LeaderLeaseName, identity, leaseTTL)
			},
		})
		log.Printf("github workflow_job webhook enabled at /webhooks/github")
	}

	startBackground := func(name string, interval time.Duration, fn func(time.Time)) {
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for now := range ticker.C {
				if useLeaderElection {
					ok, err := elector.TryAcquireLeadership(ctx, store.LeaderLeaseName, identity, leaseTTL)
					if err != nil {
						log.Printf("leader election failed: %v", err)
						continue
					}
					if !ok {
						continue
					}
				}
				fn(now)
			}
		}()
		log.Printf("background worker %s interval=%s leaderElection=%v identity=%s", name, interval, useLeaderElection, identity)
	}

	startBackground("sweep-expired", 30*time.Second, func(now time.Time) {
		service.SweepExpired(now)
	})
	startBackground("reconcile-warm", 30*time.Second, func(time.Time) {
		service.ReconcileWarmPools()
	})
	startBackground("reconcile-backend-health", 30*time.Second, func(time.Time) {
		service.ReconcileBackendHealth()
	})
	startBackground("reconcile-queue", 10*time.Second, func(now time.Time) {
		service.ReconcileQueue(context.Background(), now)
	})
	startBackground("reconcile-finished-runners", 30*time.Second, func(time.Time) {
		service.ReconcileFinishedRunners(context.Background())
	})
	startBackground("reconcile-orphaned-allocations", 30*time.Second, func(now time.Time) {
		service.ReconcileOrphanedAllocations(context.Background(), now)
	})
	startBackground("reconcile-unschedulable-pods", 30*time.Second, func(now time.Time) {
		service.ReconcileUnschedulablePods(context.Background(), now)
	})

	// Hosted overflow steers backed-up pools' jobs to GitHub-hosted runners
	// through a repository variable the workflows read in runs-on.
	var overflowBudget overflow.Budget
	if tierManager != nil {
		overflowBudget = tierManager
	}
	if hostedOverflow := overflow.New(cfg, githubClient, service.Store(), overflowBudget); hostedOverflow != nil {
		startBackground("hosted-overflow", 30*time.Second, func(now time.Time) {
			if err := hostedOverflow.Reconcile(ctx, now.UTC()); err != nil {
				log.Printf("hosted overflow: %v", err)
			}
		})
	}

	if webhookPoolsConfigured(cfg) {
		startBackground("github-webhook-inbox", 5*time.Second, func(time.Time) {
			if _, err := server.DrainGitHubWebhookInbox(context.Background()); err != nil {
				log.Printf("github webhook inbox drain: %v", err)
			}
		})
		reconcileInterval := cfg.Broker.GitHubWebhook.ReconcileInterval
		if reconcileInterval <= 0 {
			reconcileInterval = time.Minute
		}
		reconcileQueuedJobs := func() {
			if useLeaderElection {
				ok, err := elector.TryAcquireLeadership(ctx, store.LeaderLeaseName, identity, leaseTTL)
				if err != nil {
					log.Printf("queued workflow reconciliation leader election failed: %v", err)
					return
				}
				if !ok {
					return
				}
			}
			count, err := server.ReconcileQueuedGitHubJobs(ctx)
			if err != nil {
				log.Printf("queued workflow reconciliation failed: %v", err)
				return
			}
			if count > 0 {
				log.Printf("queued workflow reconciliation allocated jobs=%d", count)
			}
		}
		go reconcileQueuedJobs()
		startBackground("reconcile-github-queued-jobs", reconcileInterval, func(time.Time) { reconcileQueuedJobs() })
	}

	if cfg.Broker.ScaleSetListener.Enabled {
		var isLeader func(context.Context) (bool, error)
		if useLeaderElection {
			isLeader = func(ctx context.Context) (bool, error) {
				return elector.TryAcquireLeadership(ctx, store.LeaderLeaseName, identity, leaseTTL)
			}
		}
		startScaleSetListener(ctx, cfg, service, secretReader, isLeader)
	}

	if tierManager != nil {
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for now := range ticker.C {
				tierManager.MarkStale(cfg.Broker.TierRouting.StaleAfter, now)
			}
		}()
	}

	if capacityManager != nil {
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for now := range ticker.C {
				capacityManager.MarkStale(cfg.Broker.LiveCapacity.StaleAfter, now)
			}
		}()
	}

	addr := os.Getenv("UECB_HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}

	// /webhooks/github can be exposed publicly; bound slow header reads.
	httpServer := &http.Server{Addr: addr, Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("listening on %s stateStore=%s ha=%v", addr, strings.TrimSpace(cfg.Broker.StateStore.Type), useLeaderElection)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	cancelServer()

	// Drain: stop starting new runners, then let in-flight requests (including
	// provisions) finish within UECB_SHUTDOWN_TIMEOUT. Keep the pod's
	// terminationGracePeriodSeconds above it.
	service.BeginDrain()
	shutdownTimeout := shutdownTimeoutFromEnv()
	log.Printf("draining: new allocations paused, waiting up to %s for in-flight requests", shutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
		return
	}
	// Webhook deliveries are acknowledged before they are processed. Finish
	// the accepted ones so a rollout does not drop completed events.
	if err := server.DrainGitHubWebhook(shutdownCtx); err != nil {
		log.Printf("github webhook drain: %v", err)
	}
}

// loadBrokerConfig isolates invalid pools. Process-wide failures and a
// config whose every pool is invalid are returned as errors so main exits.
func loadBrokerConfig(path string) (model.BrokerConfig, []config.PoolBackendError, error) {
	return config.LoadServing(path)
}

func logDisabledPools(cfg model.BrokerConfig, disabled []config.PoolBackendError) {
	for _, fault := range disabled {
		backend := string(fault.Backend)
		if backend == "" {
			backend = "-"
		}
		log.Printf("CONFIG ERROR: disabled pool %s backend %s: %s", fault.Pool, backend, fault.Error())
	}
	if len(disabled) == 0 {
		return
	}
	log.Printf("CONFIG ERROR: %d pool(s) disabled by invalid config; serving %d pool(s)", len(disabled), len(cfg.Pools))
	for _, fault := range disabled {
		if fault.Pool == cfg.Broker.DefaultPool {
			log.Printf("CONFIG ERROR: broker.defaultPool %q is disabled; requests that omit a pool will fail", cfg.Broker.DefaultPool)
			break
		}
	}
}

func disabledPoolsForAPI(disabled []config.PoolBackendError) []api.DisabledPool {
	if len(disabled) == 0 {
		return nil
	}
	out := make([]api.DisabledPool, 0, len(disabled))
	for _, fault := range disabled {
		out = append(out, api.DisabledPool{
			Pool:    string(fault.Pool),
			Backend: string(fault.Backend),
			Error:   fault.Error(),
		})
	}
	return out
}

// openStateStore opens the configured store. A broken store is fatal: main
// exits instead of falling back to an empty memory store.
func openStateStore(cfg model.BrokerConfig) (store.Store, error) {
	stateStore, err := store.NewFromConfig(cfg.Broker.StateStore)
	if err != nil {
		return nil, err
	}
	if store.IsNil(stateStore) {
		return nil, fmt.Errorf("state store %q returned a nil store", cfg.Broker.StateStore.Type)
	}
	return stateStore, nil
}

func shutdownTimeoutFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("UECB_SHUTDOWN_TIMEOUT"))
	if raw == "" {
		return 10 * time.Second
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 10 * time.Second
	}
	return d
}

func webhookPoolsConfigured(cfg model.BrokerConfig) bool {
	for _, pool := range cfg.Pools {
		if len(pool.WebhookLabels) > 0 {
			return true
		}
	}
	return false
}

func expectedReplicasFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("UECB_REPLICAS"))
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func leaderIdentity(configured string) string {
	if id := strings.TrimSpace(configured); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("UECB_POD_NAME")); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("HOSTNAME")); id != "" {
		return id
	}
	return "broker"
}

func buildRegistry(cfg model.BrokerConfig, secretReader runtime.SecretReader, runnerPods kubernetesbackend.API, registrar kubernetesbackend.Registrar) (*backend.Registry, *desktopbackend.Backend) {
	desktopBackend := desktopbackend.New(cfg)
	// Preserve a logical ARC backend name when migrating its physical driver.
	// Existing allocation clients can keep pinning arc without workflow edits.
	var arcTarget backend.Backend = arcbackend.New(cfg, secretReader)
	for _, pool := range cfg.Pools {
		if pool.Backends[model.BackendARC].Driver == "kubernetes" {
			arcTarget = kubernetesbackend.NewNamed(cfg, runnerPods, registrar, model.BackendARC)
			break
		}
	}
	entries := []backend.Backend{
		arcTarget,
		codebuildbackend.New(cfg, secretReader),
		lambdabackend.New(cfg, secretReader),
		cloudbackend.New(cfg, secretReader),
		azurebackend.New(cfg, secretReader),
		azurejobsbackend.New(cfg, secretReader, registrar),
		azureVMBackend(cfg, secretReader, registrar),
		desktopBackend,
		kubernetesbackend.New(cfg, runnerPods, registrar),
		ec2backend.New(cfg, secretReader),
		gcebackend.New(cfg, secretReader),
	}
	seen := map[model.BackendName]bool{model.BackendARC: true, model.BackendAzureContainerAppsJobs: true}
	for _, pool := range cfg.Pools {
		for name, target := range pool.Backends {
			if target.Driver == "kubernetes" && !seen[name] {
				entries = append(entries, kubernetesbackend.NewNamed(cfg, runnerPods, registrar, name))
				seen[name] = true
			}
		}
	}
	// External dispatch backends register runners themselves only when a pool
	// sets registration: jit.
	for _, entry := range entries {
		if dispatcher, ok := entry.(*externaldispatch.Backend); ok {
			dispatcher.SetRegistrar(registrar)
		}
	}
	registry := backend.NewRegistry(entries...)
	return registry, desktopBackend
}

func wireDesktopActiveCounter(desktop *desktopbackend.Backend, s store.Store) {
	if desktop != nil && s != nil {
		desktop.WithActiveCounter(s)
	}
}

func azureVMBackend(cfg model.BrokerConfig, secrets runtime.SecretReader, registrar kubernetesbackend.Registrar) backend.Backend {
	client, _ := registrar.(azurevmbackend.RunnerClient)
	return azurevmbackend.NewFromRuntime(cfg, secrets, client)
}
