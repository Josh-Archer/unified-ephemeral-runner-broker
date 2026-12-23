package model

import (
	"strings"
	"time"
)

type BackendName string

const (
	BackendARC                    BackendName = "arc"
	BackendCodeBuild              BackendName = "codebuild"
	BackendLambda                 BackendName = "lambda"
	BackendCloudRun               BackendName = "cloud-run"
	BackendGCPCloudBuild          BackendName = "gcp-cloud-build" // Reserved; config cannot enable this backend.
	BackendAzureFunctions         BackendName = "azure-functions"
	BackendAzureContainerAppsJobs BackendName = "azure-container-apps-jobs"
	BackendAzureVM                BackendName = "azure-vm"
	BackendEC2                    BackendName = "ec2"
	BackendGCE                    BackendName = "gce"
	BackendDesktop                BackendName = "desktop"
	// BackendKubernetes launches one runner pod per allocation in the broker's
	// cluster. Unlike arc it does not depend on a pre-registered scale set, so
	// it works with github.scope.type owner.
	BackendKubernetes BackendName = "kubernetes"
)

type PoolName string

const (
	PoolFull PoolName = "full"
	PoolLite PoolName = "lite"
)

type CapabilityProfile string

const (
	CapabilityFull CapabilityProfile = "full"
	CapabilityLite CapabilityProfile = "lite"
)

type AllocationState string

const (
	StateReserved    AllocationState = "reserved"
	StateReady       AllocationState = "ready"
	StateWarm        AllocationState = "warm"
	StatePending     AllocationState = "pending"
	StateCanceled    AllocationState = "canceled"
	StateExpired     AllocationState = "expired"
	StateFailed      AllocationState = "failed"
	StateCompleted   AllocationState = "completed"
	StateQuarantined AllocationState = "quarantined"
)

type PriorityClass string

const (
	PriorityClassNormal PriorityClass = "normal"
	PriorityClassHigh   PriorityClass = "high"
	// Optional lane names commonly used with fairShare.priorityClasses /
	// fairShare.softReserves (for example deploy > pr > smoke). Configure weights
	// and soft reserves explicitly; these constants are documentation aids only.
	PriorityClassDeploy PriorityClass = "deploy"
	PriorityClassPR     PriorityClass = "pr"
	PriorityClassSmoke  PriorityClass = "smoke"
)

type GitHubScope struct {
	Type              string `yaml:"type" json:"type"`
	Organization      string `yaml:"organization" json:"organization"`
	Owner             string `yaml:"owner,omitempty" json:"owner,omitempty"`
	Repository        string `yaml:"repository,omitempty" json:"repository,omitempty"`
	RunnerGroupPrefix string `yaml:"runnerGroupPrefix" json:"runnerGroupPrefix"`
}

type GitHubAuth struct {
	Mode      string `yaml:"mode" json:"mode"`
	SecretRef string `yaml:"secretRef" json:"secretRef"`
	// AppID is the GitHub App ID. It may also be supplied as secret key app_id.
	AppID Stringish `yaml:"appId,omitempty" json:"appId,omitempty"`
	// InstallationID is the App installation ID. It may also be supplied as
	// secret key installation_id.
	InstallationID Stringish `yaml:"installationId,omitempty" json:"installationId,omitempty"`
}

// GitHubBranchVerifier scopes private branch lookups separately from runner registration.
type GitHubBranchVerifier struct {
	SecretRef    string   `yaml:"secretRef" json:"secretRef"`
	Repositories []string `yaml:"repositories" json:"repositories"`
}

type GitHubConfig struct {
	BranchVerifier *GitHubBranchVerifier `yaml:"branchVerifier,omitempty" json:"branchVerifier,omitempty"`
	Auth           GitHubAuth            `yaml:"auth" json:"auth"`
	Scope          GitHubScope           `yaml:"scope" json:"scope"`
}

// OIDCPolicyConfig restricts which GitHub Actions identities may allocate
// runners. Empty lists are permissive (any authenticated subject is allowed).
// When either list is non-empty, the caller's identity must match at least one
// entry across the configured lists (union of repository and owner allowlists).
//
// Entries are exact matches, or simple trailing wildcards:
//   - "owner/repo" exact repository
//   - "owner/*"    any repository under owner
//   - "owner"      exact owner (for allowedOwners)
type OIDCPolicyConfig struct {
	AllowedRepositories []string `yaml:"allowedRepositories,omitempty" json:"allowedRepositories,omitempty"`
	AllowedOwners       []string `yaml:"allowedOwners,omitempty" json:"allowedOwners,omitempty"`
	// AllowedActors additionally requires the token's actor claim (the user
	// whose event started the workflow) to be one of these logins.
	AllowedActors []string `yaml:"allowedActors,omitempty" json:"allowedActors,omitempty"`
}

const DefaultGitHubOIDCIssuer = "https://token.actions.githubusercontent.com"

// OIDCIssuerConfig configures a trusted OIDC issuer and its explicit JWT
// signature algorithm allowlist.
type OIDCIssuerConfig struct {
	Issuer            string   `yaml:"issuer" json:"issuer"`
	AllowedAlgorithms []string `yaml:"allowedAlgorithms,omitempty" json:"allowedAlgorithms,omitempty"`
	JWKSURI           string   `yaml:"jwksURI,omitempty" json:"jwksURI,omitempty"`
}

type BrokerAPIConfig struct {
	OIDCAudience string             `yaml:"oidcAudience" json:"oidcAudience"`
	OIDCPolicy   OIDCPolicyConfig   `yaml:"oidcPolicy,omitempty" json:"oidcPolicy,omitempty"`
	OIDCIssuers  []OIDCIssuerConfig `yaml:"oidcIssuers,omitempty" json:"oidcIssuers,omitempty"`
}

type StateStoreConfig struct {
	// Type selects the store backend: memory (default), file, or postgres.
	// memory and file are single-replica development/restart-recovery options.
	// postgres is the supported multi-replica shared store.
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
	// Path is required when type is file.
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// DSN is an optional direct PostgreSQL connection string when type is postgres.
	DSN string `yaml:"dsn,omitempty" json:"dsn,omitempty"`
	// DSNEnv names the environment variable that holds the PostgreSQL DSN when
	// type is postgres and DSN is empty. Defaults to UECB_STATE_STORE_DSN.
	DSNEnv string `yaml:"dsnEnv,omitempty" json:"dsnEnv,omitempty"`
	// Retention is how long finished (terminal) allocations are kept before
	// PruneTerminal deletes them. File stores default to 24h when Retention is
	// zero/unset so allocations.json stays bounded; set a negative duration to
	// disable pruning. Non-file stores leave pruning off unless Retention > 0
	// (uecb#201).
	Retention time.Duration `yaml:"retention,omitempty" json:"retention,omitempty"`
}

// HAConfig controls multi-replica coordination. When empty, HA is implied by
// stateStore.type=postgres.
type HAConfig struct {
	// Enabled forces HA coordination (leader election). Defaults to true when
	// stateStore.type is postgres.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// LeaseTTL is how long a background-work leader lease is held before renewal.
	LeaseTTL time.Duration `yaml:"leaseTTL,omitempty" json:"leaseTTL,omitempty"`
	// Identity overrides the process identity used for leader election
	// (defaults to HOSTNAME / pod name).
	Identity string `yaml:"identity,omitempty" json:"identity,omitempty"`
}

type AdmissionQueueConfig struct {
	Enabled     bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	RetryAfter  time.Duration `yaml:"retryAfter,omitempty" json:"retryAfter,omitempty"`
	MaxAttempts int           `yaml:"maxAttempts,omitempty" json:"maxAttempts,omitempty"`
}

// DefaultRegistrationTimeout is the post-launch budget when no override is set.
const DefaultRegistrationTimeout = 20 * time.Minute

type BrokerRuntimeConfig struct {
	// MaxConcurrentRunners caps broker-managed reservations across all pools and repositories.
	// Zero leaves the fleet uncapped.
	MaxConcurrentRunners int           `yaml:"maxConcurrentRunners,omitempty" json:"maxConcurrentRunners,omitempty"`
	DefaultPool          PoolName      `yaml:"defaultPool" json:"defaultPool"`
	DefaultJobTimeout    time.Duration `yaml:"defaultJobTimeout" json:"defaultJobTimeout"`
	AllowUnauthenticated bool          `yaml:"allowUnauthenticated" json:"allowUnauthenticated"`
	// RegistrationTimeout is the post-launch window for a runner to register
	// or claim a job before the allocation expires. Zero uses the default.
	RegistrationTimeout time.Duration `yaml:"registrationTimeout,omitempty" json:"registrationTimeout,omitempty"`
	// IdleTimeout is how long an ephemeral allocation may stay registered
	// without taking a job. When it elapses the runner is deregistered and
	// deleted and the allocation stops counting toward maxRunners and
	// crossPoolMaxRunners. Zero uses the default (10 minutes). A negative
	// value disables the idle reaper. Claimed jobs still run until job
	// timeout. Warm runners use warmTTL instead.
	IdleTimeout time.Duration `yaml:"idleTimeout,omitempty" json:"idleTimeout,omitempty"`
	// BackendLimits sets cross-pool capacity limits per backend name across all pools.
	BackendLimits map[BackendName]int `yaml:"backendLimits,omitempty" json:"backendLimits,omitempty"`
	// UnschedulableTimeout is how long a broker-owned runner pod may stay
	// Pending with PodScheduled=False/Unschedulable before the broker deletes
	// it, releases its allocation, and lets the job retry on another backend.
	// Zero uses the default (2 minutes). A negative value disables the reaper.
	UnschedulableTimeout time.Duration `yaml:"unschedulableTimeout,omitempty" json:"unschedulableTimeout,omitempty"`
	// OrphanCleanup is the broker-side stuck-allocation reaper. Active
	// reserved/ready allocations past expires_at (+ optional gracePeriod) are
	// marked terminal so maxRunners capacity is released when finalize never runs.
	OrphanCleanup struct {
		Enabled       bool          `yaml:"enabled" json:"enabled"`
		QuarantineTTL time.Duration `yaml:"quarantineTTL" json:"quarantineTTL"`
		// GracePeriod is extra time after job_timeout (allocation expires_at)
		// before the reaper marks the allocation terminal and releases capacity.
		// Zero (default) reaps immediately when expires_at is reached.
		GracePeriod time.Duration `yaml:"gracePeriod,omitempty" json:"gracePeriod,omitempty"`
	} `yaml:"orphanCleanup" json:"orphanCleanup"`
	API          BrokerAPIConfig      `yaml:"api" json:"api"`
	StateStore   StateStoreConfig     `yaml:"stateStore,omitempty" json:"stateStore,omitempty"`
	HA           HAConfig             `yaml:"ha,omitempty" json:"ha,omitempty"`
	Queue        AdmissionQueueConfig `yaml:"queue,omitempty" json:"queue,omitempty"`
	TierRouting  TierRoutingConfig    `yaml:"tierRouting,omitempty" json:"tierRouting,omitempty"`
	LiveCapacity LiveCapacityConfig   `yaml:"liveCapacity,omitempty" json:"liveCapacity,omitempty"`
	QualityAware QualityAwareConfig   `yaml:"qualityAware,omitempty" json:"qualityAware,omitempty"`
	ARCFirst     ARCFirstConfig       `yaml:"arcFirst,omitempty" json:"arcFirst,omitempty"`
	Webhooks     WebhooksConfig       `yaml:"webhooks,omitempty" json:"webhooks,omitempty"`
	// GitHubWebhook configures the inbound POST /webhooks/github endpoint used
	// by pools that set webhookLabels.
	GitHubWebhook GitHubWebhookConfig `yaml:"githubWebhook,omitempty" json:"githubWebhook,omitempty"`
	// SizeClasses maps a runner size class (small, default, large, build) to
	// the CPU, memory, and ephemeral-storage shape of the runner and dind
	// containers, and optionally the backends allowed to serve it. Jobs opt in
	// with a runs-on label size-<name>. No size label selects default. When
	// default is omitted, the pod template's resources are left unchanged.
	SizeClasses map[string]SizeClassConfig `yaml:"sizeClasses,omitempty" json:"sizeClasses,omitempty"`
	// ScaleSetListener receives Runner Scale Set messages for pools that set
	// scaleSet. Disabled by default; see docs/scaleset-listener.md.
	ScaleSetListener ScaleSetListenerConfig `yaml:"scaleSetListener,omitempty" json:"scaleSetListener,omitempty"`
}

// ARCFirstConfig controls how long automatic allocations wait for local ARC
// capacity before falling back. A zero SaturationWait skips the wait; config
// defaults supply two seconds when the field is omitted.
type ARCFirstConfig struct {
	SaturationWait time.Duration `yaml:"saturationWait,omitempty" json:"saturationWait,omitempty"`
	PollInterval   time.Duration `yaml:"pollInterval,omitempty" json:"pollInterval,omitempty"`
}

// GitHubWebhookConfig holds the shared secret used to verify X-Hub-Signature-256
// on inbound GitHub workflow_job deliveries. Prefer secretRef for production.
type GitHubWebhookConfig struct {
	Secret    string `yaml:"secret,omitempty" json:"secret,omitempty"`
	SecretRef string `yaml:"secretRef,omitempty" json:"secretRef,omitempty"`
	// SecretKey is the key inside SecretRef (default: webhook_secret).
	SecretKey string `yaml:"secretKey,omitempty" json:"secretKey,omitempty"`
	// AllowForkPullRequests lets jobs whose code comes from another repository
	// (pull requests from forks) get a runner under github.scope.type owner.
	// Off by default: anyone can open such a pull request on a public
	// repository and choose its runs-on labels.
	AllowForkPullRequests bool `yaml:"allowForkPullRequests,omitempty" json:"allowForkPullRequests,omitempty"`
	// AllowedActors, when set, gives runners only to workflow runs that were
	// both created (actor) and started or re-run (triggering_actor) by one of
	// these GitHub logins. Pushes and pull requests by collaborators or bots,
	// and re-runs of their runs, get no runner. Matching is case-insensitive.
	AllowedActors []string `yaml:"allowedActors,omitempty" json:"allowedActors,omitempty"`
	// ReconcileInterval polls GitHub for queued jobs that arrived before a
	// webhook was delivered. The runtime defaults this to one minute.
	ReconcileInterval time.Duration `yaml:"reconcileInterval,omitempty" json:"reconcileInterval,omitempty"`
	// ReconcileRepositories, when set, limits queued-job reconcile to these
	// owner/name repositories. Empty keeps the previous behavior: every
	// repository visible to github.scope is scanned. The GitHub scope's
	// owner/repository (when both are set) is always included and scanned
	// first so a missed webhook for that repository is recovered on the
	// next cycle.
	ReconcileRepositories []string `yaml:"reconcileRepositories,omitempty" json:"reconcileRepositories,omitempty"`
}

const (
	// ScaleSetModeObserve logs assigned-job demand and leaves webhook delivery
	// and queued-run reconcile in place.
	ScaleSetModeObserve = "observe"
	// ScaleSetModeAllocate places runners from scale-set statistics and stops
	// webhook allocation and queued-run reconcile for those pools.
	ScaleSetModeAllocate = "allocate"
)

// ScaleSetListenerConfig turns on the Runner Scale Set message listener.
// The listener long-polls a message session per pool. It does not list queued
// workflow runs. Mode defaults to observe.
type ScaleSetListenerConfig struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Mode is observe (default) or allocate.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// SessionSecretRef is a Kubernetes secret whose keys are scale set names.
	// Each value is the message-session JSON (sessionId, messageQueueUrl,
	// messageQueueAccessToken, statistics). Required when Enabled is true.
	SessionSecretRef string `yaml:"sessionSecretRef,omitempty" json:"sessionSecretRef,omitempty"`
}

// EffectiveMode returns observe when Mode is empty.
func (c ScaleSetListenerConfig) EffectiveMode() string {
	switch strings.TrimSpace(c.Mode) {
	case "", ScaleSetModeObserve:
		return ScaleSetModeObserve
	case ScaleSetModeAllocate:
		return ScaleSetModeAllocate
	default:
		return strings.TrimSpace(c.Mode)
	}
}

// Allocates reports whether this listener should place runners and suppress
// webhook plus queued-run demand for the pools it owns.
func (c ScaleSetListenerConfig) Allocates() bool {
	return c.Enabled && c.EffectiveMode() == ScaleSetModeAllocate
}

// WebhooksConfig controls outbound allocation lifecycle event delivery.
// When enabled, the broker POSTs signed JSON payloads to each endpoint for
// ready and terminal transitions (failed, expired, completed, canceled).
type WebhooksConfig struct {
	Enabled        bool                    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Timeout        time.Duration           `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxAttempts    int                     `yaml:"maxAttempts,omitempty" json:"maxAttempts,omitempty"`
	InitialBackoff time.Duration           `yaml:"initialBackoff,omitempty" json:"initialBackoff,omitempty"`
	MaxBackoff     time.Duration           `yaml:"maxBackoff,omitempty" json:"maxBackoff,omitempty"`
	Endpoints      []WebhookEndpointConfig `yaml:"endpoints,omitempty" json:"endpoints,omitempty"`
}

// WebhookEndpointConfig describes one subscriber URL and how to sign deliveries.
// Prefer signingSecretRef for production; signingSecret is useful for local tests.
// Events filters which lifecycle names are sent; empty means all supported events.
type WebhookEndpointConfig struct {
	URL              string `yaml:"url" json:"url"`
	SigningSecret    string `yaml:"signingSecret,omitempty" json:"signingSecret,omitempty"`
	SigningSecretRef string `yaml:"signingSecretRef,omitempty" json:"signingSecretRef,omitempty"`
	// SigningSecretKey is the key inside SigningSecretRef (default: signing_secret).
	SigningSecretKey string   `yaml:"signingSecretKey,omitempty" json:"signingSecretKey,omitempty"`
	Events           []string `yaml:"events,omitempty" json:"events,omitempty"`
}

// LiveCapacityConfig controls optional provider-reported capacity routing.
// When disabled, the broker uses only local scheduler accounting and
// configured maxRunners. When enabled, backends that implement Capacity()
// (SDK adapters, built-in arc/desktop, and HTTP-dispatch capacity_url) are
// polled out of band and exhausted providers are filtered before scheduler
// selection.
type LiveCapacityConfig struct {
	Enabled          bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	RefreshInterval  time.Duration `yaml:"refreshInterval,omitempty" json:"refreshInterval,omitempty"`
	StaleAfter       time.Duration `yaml:"staleAfter,omitempty" json:"staleAfter,omitempty"`
	ProbeTimeout     time.Duration `yaml:"probeTimeout,omitempty" json:"probeTimeout,omitempty"`
	FailureMode      string        `yaml:"failureMode,omitempty" json:"failureMode,omitempty"`
	RefreshOnStartup bool          `yaml:"refreshOnStartup,omitempty" json:"refreshOnStartup,omitempty"`
}

// QualityAwareConfig controls optional quality-aware auto backend selection.
// When enabled, unpinned allocations rank eligible backends by free slots,
// historical success rate, p95 ready latency, and recent capacity errors.
// Pins, capability filters, tier, live capacity, and admission still apply
// first; provision failure still falls back to remaining eligible backends.
type QualityAwareConfig struct {
	Enabled    bool                `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Window     time.Duration       `yaml:"window,omitempty" json:"window,omitempty"`
	MinSamples int                 `yaml:"minSamples,omitempty" json:"minSamples,omitempty"`
	Weights    QualityAwareWeights `yaml:"weights,omitempty" json:"weights,omitempty"`
}

// QualityAwareWeights scales score components. Zero values use defaults when
// every weight is zero; explicit zeros are otherwise preserved only if at least
// one weight is non-zero (see quality.Weights.Normalize).
type QualityAwareWeights struct {
	FreeSlots      float64 `yaml:"freeSlots,omitempty" json:"freeSlots,omitempty"`
	SuccessRate    float64 `yaml:"successRate,omitempty" json:"successRate,omitempty"`
	Latency        float64 `yaml:"latency,omitempty" json:"latency,omitempty"`
	CapacityErrors float64 `yaml:"capacityErrors,omitempty" json:"capacityErrors,omitempty"`
}

type TierRoutingConfig struct {
	Enabled          bool                 `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	RefreshInterval  time.Duration        `yaml:"refreshInterval,omitempty" json:"refreshInterval,omitempty"`
	StaleAfter       time.Duration        `yaml:"staleAfter,omitempty" json:"staleAfter,omitempty"`
	FailureMode      string               `yaml:"failureMode,omitempty" json:"failureMode,omitempty"`
	FallbackBackends []BackendName        `yaml:"fallbackBackends,omitempty" json:"fallbackBackends,omitempty"`
	Prometheus       TierPrometheusConfig `yaml:"prometheus,omitempty" json:"prometheus,omitempty"`
	// BackendAdmissionChecks apply to the named service across all pools.
	// All evidence checks must pass before an allocation; none override tier,
	// spend, or launch-limit policy.
	BackendAdmissionChecks map[BackendName][]TierAdmissionCheckConfig `yaml:"backendAdmissionChecks,omitempty" json:"backendAdmissionChecks,omitempty"`
	Providers              map[string]TierProviderConfig              `yaml:"providers,omitempty" json:"providers,omitempty"`
	RunnerLimits           map[BackendName]TierRunnerLimitConfig      `yaml:"runnerLimits,omitempty" json:"runnerLimits,omitempty"`
	ProviderRules          []ProviderTierRuleConfig                   `yaml:"providerRules,omitempty" json:"providerRules,omitempty"`
	RefreshOnStartup       bool                                       `yaml:"refreshOnStartup,omitempty" json:"refreshOnStartup,omitempty"`
}

// TierAdmissionCheckConfig requires explicit current service-scoped evidence.
type TierAdmissionCheckConfig struct {
	Name  string `yaml:"name" json:"name"`
	Query string `yaml:"query" json:"query"`
}

// TierRunnerLimitConfig lowers a backend's cross-pool admission cap using a
// single Prometheus pressure sample shared by every pool.
type TierRunnerLimitConfig struct {
	UsageQuery string                `yaml:"usageQuery" json:"usageQuery"`
	Steps      []TierRunnerLimitStep `yaml:"steps" json:"steps"`
}

type TierRunnerLimitStep struct {
	At           float64 `yaml:"at" json:"at"`
	RecoverBelow float64 `yaml:"recoverBelow" json:"recoverBelow"`
	MaxRunners   int     `yaml:"maxRunners" json:"maxRunners"`
}

type TierPrometheusConfig struct {
	URL       string        `yaml:"url,omitempty" json:"url,omitempty"`
	Timeout   time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	SecretRef string        `yaml:"secretRef,omitempty" json:"secretRef,omitempty"`
}

type TierProviderConfig struct {
	Provider         string            `yaml:"provider,omitempty" json:"provider,omitempty"`
	Mode             string            `yaml:"mode,omitempty" json:"mode,omitempty"`
	SecretRef        string            `yaml:"secretRef,omitempty" json:"secretRef,omitempty"`
	AccountID        string            `yaml:"accountId,omitempty" json:"accountId,omitempty"`
	SubscriptionID   string            `yaml:"subscriptionId,omitempty" json:"subscriptionId,omitempty"`
	ProjectID        string            `yaml:"projectId,omitempty" json:"projectId,omitempty"`
	BillingAccountID string            `yaml:"billingAccountId,omitempty" json:"billingAccountId,omitempty"`
	BudgetName       string            `yaml:"budgetName,omitempty" json:"budgetName,omitempty"`
	Region           string            `yaml:"region,omitempty" json:"region,omitempty"`
	Labels           map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type CircuitBreakerConfig struct {
	Enabled                  bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	FailureThreshold         int           `yaml:"failureThreshold,omitempty" json:"failureThreshold,omitempty"`
	EvaluationWindow         time.Duration `yaml:"evaluationWindow,omitempty" json:"evaluationWindow,omitempty"`
	OpenDuration             time.Duration `yaml:"openDuration,omitempty" json:"openDuration,omitempty"`
	ProbeInterval            time.Duration `yaml:"probeInterval,omitempty" json:"probeInterval,omitempty"`
	ProbeTimeout             time.Duration `yaml:"probeTimeout,omitempty" json:"probeTimeout,omitempty"`
	RecoverySuccessThreshold int           `yaml:"recoverySuccessThreshold,omitempty" json:"recoverySuccessThreshold,omitempty"`
	HalfOpenMaxRequests      int           `yaml:"halfOpenMaxRequests,omitempty" json:"halfOpenMaxRequests,omitempty"`
	TripReasons              []string      `yaml:"tripReasons,omitempty" json:"tripReasons,omitempty"`
}

type RateLimitConfig struct {
	// RollingDayStarts counts attempted cold launches across the prior 24 hours.
	// Zero disables this cap. A positive value requires durable admission.
	RollingDayStarts int `yaml:"rollingDayStarts,omitempty" json:"rollingDayStarts,omitempty"`
	// RollingDayStartGroup shares this cold-launch limit with other cloud
	// backends declaring the same group and limit in this pool.
	RollingDayStartGroup string        `yaml:"rollingDayStartGroup,omitempty" json:"rollingDayStartGroup,omitempty"`
	Enabled              bool          `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Permits              int           `yaml:"permits,omitempty" json:"permits,omitempty"`
	Interval             time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	Burst                int           `yaml:"burst,omitempty" json:"burst,omitempty"`
}

// BudgetConfig is an optional per-backend allocation budget guardrail.
// When enabled, the broker tracks successful ready allocations against daily
// and/or monthly operator-set quotas (UTC calendar windows) and marks the
// backend ineligible once either limit is exceeded. This is orthogonal to
// tierRouting (provider billing APIs) and rateLimit (short cold-launch windows).
//
// Counters are local by default and can be shared across replicas via the
// admission state document. Pluggable external sources (metrics/cloud APIs)
// may override reported usage when wired into the budget tracker.
type BudgetConfig struct {
	Enabled               bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	MaxAllocationsDaily   int  `yaml:"maxAllocationsDaily,omitempty" json:"maxAllocationsDaily,omitempty"`
	MaxAllocationsMonthly int  `yaml:"maxAllocationsMonthly,omitempty" json:"maxAllocationsMonthly,omitempty"`
}

type DesktopConfig struct {
	Address   string `yaml:"address" json:"address"`
	CheckPort int    `yaml:"checkPort" json:"checkPort"`
}

// KubernetesNodeGuardConfig gates a target on fresh cluster admission state.
// Matching labels are also enforced on every runner pod at scheduling time.
type KubernetesNodeGuardConfig struct {
	NodeName       string            `yaml:"nodeName" json:"nodeName"`
	RequiredLabels map[string]string `yaml:"requiredLabels" json:"requiredLabels"`
}

// KubernetesBackendConfig configures the kubernetes backend's runner pods.
type KubernetesBackendConfig struct {
	// PodLabels and PodAnnotations attach operator metadata; broker ownership labels win.
	PodLabels      map[string]string          `yaml:"podLabels,omitempty" json:"podLabels,omitempty"`
	PodAnnotations map[string]string          `yaml:"podAnnotations,omitempty" json:"podAnnotations,omitempty"`
	NodeGuard      *KubernetesNodeGuardConfig `yaml:"nodeGuard,omitempty" json:"nodeGuard,omitempty"`
	// EphemeralStorageClass enables failure detection for Pod-owned claims
	// using this class and pauses admission when provisioning is unavailable.
	EphemeralStorageClass string `yaml:"ephemeralStorageClass,omitempty" json:"ephemeralStorageClass,omitempty"`
	// Namespace holds the runner pods. Empty means the broker's namespace.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	// Image is the actions runner image for the runner container when PodSpec
	// does not set one. Defaults to ghcr.io/actions/actions-runner:latest; the
	// container command defaults to /home/runner/run.sh.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// RunnerContainer names the container in PodSpec that runs the actions
	// runner and receives its just-in-time config. Defaults to "runner".
	RunnerContainer string `yaml:"runnerContainer,omitempty" json:"runnerContainer,omitempty"`
	// PodSpec is a Kubernetes PodSpec (affinity, resources, a dind sidecar,
	// volumes, ...) used as the template for every runner pod. When empty the
	// pod has only the runner container.
	PodSpec map[string]any `yaml:"podSpec,omitempty" json:"podSpec,omitempty"`
	// DeadlineGrace is added to the job timeout to form the pod's
	// activeDeadlineSeconds. Defaults to 10 minutes.
	DeadlineGrace time.Duration `yaml:"deadlineGrace,omitempty" json:"deadlineGrace,omitempty"`
}

// Runner registration modes for external dispatch backends.
const (
	// RunnerRegistrationLauncher is the default: the launcher behind the
	// dispatch URL registers the runner and needs its own GitHub credential.
	RunnerRegistrationLauncher = "launcher"
	// RunnerRegistrationJIT makes the broker register the runner and send the
	// single-use just-in-time configuration as jit_config on the dispatch
	// request, so the launcher and the runner need no GitHub credential.
	RunnerRegistrationJIT = "jit"
)

type BackendConfig struct {
	// Driver allows an independently counted target using a built-in adapter.
	Driver string `yaml:"driver,omitempty" json:"driver,omitempty"`
	// Registration selects who registers the runner of an external dispatch
	// backend: RunnerRegistrationLauncher (default) or RunnerRegistrationJIT.
	Registration string `yaml:"registration,omitempty" json:"registration,omitempty"`
	Enabled      bool   `yaml:"enabled" json:"enabled"`
	Healthy      bool   `yaml:"healthy" json:"healthy"`
	MaxRunners   int    `yaml:"maxRunners" json:"maxRunners"`
	// CrossPoolMaxRunners limits concurrent active allocations for this backend across all pools.
	CrossPoolMaxRunners int `yaml:"crossPoolMaxRunners,omitempty" json:"crossPoolMaxRunners,omitempty"`
	// CapacityGroup names backends that share one scheduling cap, typically
	// because required pod anti-affinity pins them to the same nodes. Empty
	// means the broker derives a group from matching node placement and
	// required anti-affinity topology keys when it can.
	CapacityGroup string `yaml:"capacityGroup,omitempty" json:"capacityGroup,omitempty"`
	// CapacityGroupMax is the shared cap for CapacityGroup. Zero means use a
	// derived cap (the number of pinned hostnames when anti-affinity is
	// per-hostname) or no extra cap when nothing can be derived.
	CapacityGroupMax    int           `yaml:"capacityGroupMax,omitempty" json:"capacityGroupMax,omitempty"`
	RegistrationTimeout time.Duration `yaml:"registrationTimeout,omitempty" json:"registrationTimeout,omitempty"`
	// IdleTimeout overrides broker.idleTimeout for this backend. Zero inherits
	// the broker value (or the 10 minute default). A negative value disables
	// the idle reaper for this backend only.
	IdleTimeout time.Duration `yaml:"idleTimeout,omitempty" json:"idleTimeout,omitempty"`
	WarmMin     int           `yaml:"warmMin" json:"warmMin"`
	WarmMax     int           `yaml:"warmMax" json:"warmMax"`
	WarmTTL     time.Duration `yaml:"warmTTL,omitempty" json:"warmTTL,omitempty"`
	// WarmSchedule optionally gates warmMin/warmMax to calendar windows on
	// backends that may hold idle runners (ARC, Kubernetes, EC2, GCE, ephemeral
	// azure-vm). Outside every window the effective target is zero. Serverless
	// backends refuse always-on warm; a schedule there is not launched.
	WarmSchedule *WarmScheduleConfig `yaml:"warmSchedule,omitempty" json:"warmSchedule,omitempty"`
	Weight       int                 `yaml:"weight,omitempty" json:"weight,omitempty"`
	// CostClass ranks relative expense for scheduler tie-breaking when free
	// capacity is equal. Lower is cheaper. Zero means use the built-in default
	// for the backend name (cluster-local first, then free-tier cloud, then VMs).
	CostClass int `yaml:"costClass,omitempty" json:"costClass,omitempty"`
	// EstimatedCostPerAllocation is the operator's estimated cost, in currency
	// units, of one successful allocation. Zero uses the effective cost class
	// as a relative unit so every backend still exports a comparable series.
	// The value is an operator estimate for dashboards, not a cloud bill.
	EstimatedCostPerAllocation float64               `yaml:"estimatedCostPerAllocation,omitempty" json:"estimatedCostPerAllocation,omitempty"`
	MaxJobDuration             time.Duration         `yaml:"maxJobDuration,omitempty" json:"maxJobDuration,omitempty"`
	Capabilities               []string              `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	RunnerLabel                string                `yaml:"runnerLabel,omitempty" json:"runnerLabel,omitempty"`
	AzureVM                    *AzureVMBackendConfig `yaml:"azureVM,omitempty" json:"azureVM,omitempty"`
	Template                   string                `yaml:"template,omitempty" json:"template,omitempty"`
	SecretRef                  string                `yaml:"secretRef,omitempty" json:"secretRef,omitempty"`
	CircuitBreaker             CircuitBreakerConfig  `yaml:"circuitBreaker,omitempty" json:"circuitBreaker,omitempty"`
	RateLimit                  RateLimitConfig       `yaml:"rateLimit,omitempty" json:"rateLimit,omitempty"`
	Budget                     BudgetConfig          `yaml:"budget,omitempty" json:"budget,omitempty"`
	// FreshPressureQuery uses the already configured Prometheus endpoint at
	// allocation time. Only a measured scalar value of exactly 1 admits;
	// transport failure and missing samples never use tier fallback.
	FreshPressureQuery string                   `yaml:"freshPressureQuery,omitempty" json:"freshPressureQuery,omitempty"`
	TierRules          []TierRuleConfig         `yaml:"tierRules,omitempty" json:"tierRules,omitempty"`
	Desktop            *DesktopConfig           `yaml:"desktop,omitempty" json:"desktop,omitempty"`
	Kubernetes         *KubernetesBackendConfig `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
}

// AzureVMBackendConfig opts persistent repository runners into managed leases.
type AzureVMBackendConfig struct {
	Repository  string   `yaml:"repository" json:"repository"`
	RunnerNames []string `yaml:"runnerNames" json:"runnerNames"`
}

// WarmScheduleConfig controls when warm pool targets apply. With no windows,
// warmMin/warmMax apply continuously. With one or more windows, warm capacity
// is maintained only while "now" falls inside a matching window; outside all
// windows the effective warm target is zero (idle warm runners are recycled).
type WarmScheduleConfig struct {
	// Timezone is an IANA name such as "America/New_York". Empty means UTC.
	Timezone string `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	// Windows are OR-ed: any matching window activates warm capacity.
	Windows []WarmWindowConfig `yaml:"windows,omitempty" json:"windows,omitempty"`
}

// WarmWindowConfig is a local-time interval when warm capacity is desired.
// Start and End use 24h "HH:MM" or "HH:MM:SS". When End is before or equal to
// Start, the window crosses midnight (e.g. 22:00–06:00).
type WarmWindowConfig struct {
	// Days lists weekday names (mon..sun). Empty means every day.
	Days  []string `yaml:"days,omitempty" json:"days,omitempty"`
	Start string   `yaml:"start" json:"start"`
	End   string   `yaml:"end" json:"end"`
	// Optional per-window overrides of backend warmMin/warmMax.
	WarmMin *int `yaml:"warmMin,omitempty" json:"warmMin,omitempty"`
	WarmMax *int `yaml:"warmMax,omitempty" json:"warmMax,omitempty"`
}

type TierRuleConfig struct {
	Name               string        `yaml:"name,omitempty" json:"name,omitempty"`
	ProviderRef        string        `yaml:"providerRef,omitempty" json:"providerRef,omitempty"`
	Dimension          string        `yaml:"dimension,omitempty" json:"dimension,omitempty"`
	UsageQuery         string        `yaml:"usageQuery,omitempty" json:"usageQuery,omitempty"`
	BurnRateQuery      string        `yaml:"burnRateQuery,omitempty" json:"burnRateQuery,omitempty"`
	LimitSources       []string      `yaml:"limitSources,omitempty" json:"limitSources,omitempty"`
	Combine            string        `yaml:"combine,omitempty" json:"combine,omitempty"`
	SoftLimitRatio     float64       `yaml:"softLimitRatio,omitempty" json:"softLimitRatio,omitempty"`
	HardLimitRatio     float64       `yaml:"hardLimitRatio,omitempty" json:"hardLimitRatio,omitempty"`
	MinRemainingCredit float64       `yaml:"minRemainingCredit,omitempty" json:"minRemainingCredit,omitempty"`
	ProjectionWindow   time.Duration `yaml:"projectionWindow,omitempty" json:"projectionWindow,omitempty"`
	Action             string        `yaml:"action,omitempty" json:"action,omitempty"`
}

type ProviderTierRuleConfig struct {
	Name               string        `yaml:"name,omitempty" json:"name,omitempty"`
	ProviderRef        string        `yaml:"providerRef,omitempty" json:"providerRef,omitempty"`
	Backends           []BackendName `yaml:"backends,omitempty" json:"backends,omitempty"`
	UsageQuery         string        `yaml:"usageQuery,omitempty" json:"usageQuery,omitempty"`
	BurnRateQuery      string        `yaml:"burnRateQuery,omitempty" json:"burnRateQuery,omitempty"`
	SoftLimitRatio     float64       `yaml:"softLimitRatio,omitempty" json:"softLimitRatio,omitempty"`
	HardLimitRatio     float64       `yaml:"hardLimitRatio,omitempty" json:"hardLimitRatio,omitempty"`
	MinRemainingCredit float64       `yaml:"minRemainingCredit,omitempty" json:"minRemainingCredit,omitempty"`
	ProjectionWindow   time.Duration `yaml:"projectionWindow,omitempty" json:"projectionWindow,omitempty"`
	Action             string        `yaml:"action,omitempty" json:"action,omitempty"`
}

type FairShareConfig struct {
	Enabled         bool          `yaml:"enabled" json:"enabled"`
	UsageWindow     time.Duration `yaml:"usageWindow,omitempty" json:"usageWindow,omitempty"`
	StarvationAfter time.Duration `yaml:"starvationAfter,omitempty" json:"starvationAfter,omitempty"`
	// PriorityClasses maps priority_class / lane names to positive weights.
	// Higher weight ranks better under fair-share scoring and is treated as a
	// higher lane for soft-reserve protection (for example deploy:3, pr:2, smoke:1).
	PriorityClasses map[string]int `yaml:"priorityClasses,omitempty" json:"priorityClasses,omitempty"`
	// SoftReserves holds slots per priority class (or lane) on each backend so
	// lower-weight classes cannot fill maxRunners and starve higher lanes.
	// A request only sees soft reserves for classes with strictly higher weight
	// as unavailable capacity: effectiveMax = maxRunners - sum(higher softReserves).
	// Soft reserves never exceed hard maxRunners for the protected class itself.
	SoftReserves map[string]int `yaml:"softReserves,omitempty" json:"softReserves,omitempty"`
	// Quotas are optional hard caps on concurrent active allocations per tenant
	// (repo, workflow label, or other queue identity passed as tenant).
	Quotas map[string]int `yaml:"quotas,omitempty" json:"quotas,omitempty"`
}

// APIWorkflowAdmissionConfig makes a pool cold and available only to an
// exact signed GitHub Actions workflow_dispatch first attempt on main.
type APIWorkflowAdmissionConfig struct {
	Repository  string    `yaml:"repository" json:"repository"`
	Actor       string    `yaml:"actor" json:"actor"`
	WorkflowRef string    `yaml:"workflowRef" json:"workflowRef"`
	SHA         string    `yaml:"sha" json:"sha"`
	ExpiresAt   time.Time `yaml:"expiresAt" json:"expiresAt"`
}

type RoutingMode string

const (
	RoutingOverflow   RoutingMode = "overflow"
	RoutingRoundRobin RoutingMode = "round-robin"
	RoutingPercentage RoutingMode = "percentage"
)

// MaxPercentageWeight bounds the size of the weighted round-robin ring.
const MaxPercentageWeight = 100

type PoolConfig struct {
	RoutingMode          RoutingMode                 `yaml:"routingMode,omitempty" json:"routingMode,omitempty"`
	APIWorkflowAdmission *APIWorkflowAdmissionConfig `yaml:"apiWorkflowAdmission,omitempty" json:"apiWorkflowAdmission,omitempty"`
	Name                 PoolName                    `yaml:"name" json:"name"`
	Labels               []string                    `yaml:"labels" json:"labels"`
	Scheduler            string                      `yaml:"scheduler" json:"scheduler"`
	FairShare            FairShareConfig             `yaml:"fairShare,omitempty" json:"fairShare,omitempty"`
	// WebhookLabels opts the pool into workflow_job webhook-driven allocation.
	// A queued job whose runs-on labels are all contained in this set (and that
	// names at least one label besides self-hosted) is allocated from this pool;
	// runners register with these static labels instead of a per-allocation one.
	// WebhookJobTimeout bounds webhook jobs, which do not expose their workflow
	// timeout. Zero uses broker.defaultJobTimeout; API allocations are unchanged.
	WebhookJobTimeout time.Duration `yaml:"webhookJobTimeout,omitempty" json:"webhookJobTimeout,omitempty"`
	WebhookLabels     []string      `yaml:"webhookLabels,omitempty" json:"webhookLabels,omitempty"`
	// RegistrationTimeout overrides broker.registrationTimeout for this pool.
	RegistrationTimeout time.Duration `yaml:"registrationTimeout,omitempty" json:"registrationTimeout,omitempty"`
	// WebhookRepositories limits which repositories' workflow_job deliveries
	// this pool serves ("owner/repo" or "owner/*", case-insensitive). Empty
	// serves every repository the GitHub scope accepts. Use it under owner
	// scope to keep privileged pools to the repositories they were built for.
	WebhookRepositories []string `yaml:"webhookRepositories,omitempty" json:"webhookRepositories,omitempty"`
	// WebhookWorkflowTrust makes this an exact metadata-gated webhook-only
	// launch pool. Nil leaves legacy webhook routing and API callers unchanged.
	WebhookWorkflowTrust *WebhookWorkflowTrust `yaml:"webhookWorkflowTrust,omitempty" json:"webhookWorkflowTrust,omitempty"`
	// ScaleSet registers this pool as one Runner Scale Set. Name is the
	// runs-on label. ID is the scale set id from the admin API. Both are
	// required together. The listener ignores the pool until
	// broker.scaleSetListener.enabled is true.
	ScaleSet          PoolScaleSetConfig            `yaml:"scaleSet,omitempty" json:"scaleSet,omitempty"`
	CapabilityProfile CapabilityProfile             `yaml:"capabilityProfile" json:"capabilityProfile"`
	Backends          map[BackendName]BackendConfig `yaml:"backends" json:"backends"`
	// HostedOverflow sends this pool's jobs to GitHub-hosted runners while
	// the pool is backed up, by flipping a repository Actions variable that
	// the workflows read in runs-on.
	HostedOverflow *HostedOverflowConfig `yaml:"hostedOverflow,omitempty" json:"hostedOverflow,omitempty"`
}

// WebhookWorkflowTrust is a cold-launch policy, not a GitHub runner
// assignment policy. Shared static runner labels do not bind job execution.
type WebhookWorkflowTrust struct {
	Rules []WebhookWorkflowRule `yaml:"rules" json:"rules"`
}

// WebhookWorkflowRule identifies a job from an exact owner repository and
// workflow. Only first attempts by the repository owner at current protected
// main are admitted, and the allowed event must be push or workflow_dispatch.
type WebhookWorkflowRule struct {
	Repository string `yaml:"repository" json:"repository"`
	Path       string `yaml:"path" json:"path"`
	Job        string `yaml:"job" json:"job"`
	Event      string `yaml:"event" json:"event"`
}

func (p PoolConfig) EffectiveRoutingMode() RoutingMode {
	if p.RoutingMode == "" {
		return RoutingOverflow
	}
	return p.RoutingMode
}

// HostedOverflowBudgetBackend is the tier-routing key that hostedOverflow
// budget rules are evaluated under. It is not a real backend.
const HostedOverflowBudgetBackend BackendName = "github-hosted"

// HostedOverflowConfig lets jobs that would wait for this pool run on
// GitHub-hosted runners instead. GitHub cannot move a queued job to another
// runner, so the broker decides before jobs are queued: it sets a repository
// Actions variable that the workflows use in runs-on, for example
//
//	runs-on: ${{ vars.UECB_SHARED_RUNS_ON || 'uecb-shared' }}
//
// The variable holds HostedValue while the pool is backed up and SelfHostedValue
// otherwise. Private repositories only switch while every BudgetRule is under
// its limit (GitHub bills their minutes); public repositories run on standard
// GitHub-hosted runners at no charge and switch regardless.
type HostedOverflowConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Variable is the repository Actions variable name, e.g. UECB_SHARED_RUNS_ON.
	Variable string `yaml:"variable" json:"variable"`
	// SelfHostedValue is the runs-on label used while the pool keeps up.
	SelfHostedValue string `yaml:"selfHostedValue" json:"selfHostedValue"`
	// HostedValue is the runs-on label used while the pool is backed up.
	HostedValue string `yaml:"hostedValue" json:"hostedValue"`
	// Repositories ("owner/repo") whose variable the broker manages.
	Repositories []string `yaml:"repositories" json:"repositories"`
	// SelfHostedOnlyRepositories is a subset of Repositories that must never overflow.
	// Keep Enabled true so reconciliation restores their existing hosted variables.
	SelfHostedOnlyRepositories []string `yaml:"selfHostedOnlyRepositories,omitempty" json:"selfHostedOnlyRepositories,omitempty"`
	// SaturateAfter is how long an allocation must wait (queued for capacity,
	// or reserved with no registered runner yet) before the pool counts as
	// backed up. Defaults to 2m.
	SaturateAfter time.Duration `yaml:"saturateAfter,omitempty" json:"saturateAfter,omitempty"`
	// RecoverAfter is how long the pool must have no waiting allocations
	// before jobs return to self-hosted runners. Defaults to 5m.
	RecoverAfter time.Duration `yaml:"recoverAfter,omitempty" json:"recoverAfter,omitempty"`
	// BudgetRules gate private repositories, evaluated through
	// broker.tierRouting under backend "github-hosted". When Prometheus has no
	// valid reading (or no rules are configured), the controller falls back to
	// querying GitHub's billing API (via BillingTokenEnv) and then to
	// estimating monthly hosted minutes from repository workflow jobs, failing
	// open if all sources are unavailable.
	BudgetRules []TierRuleConfig `yaml:"budgetRules,omitempty" json:"budgetRules,omitempty"`
	// BillingUser is the GitHub user account queried by the direct billing
	// API fallback. Defaults to the owner of the first configured repository.
	BillingUser string `yaml:"billingUser,omitempty" json:"billingUser,omitempty"`
	// BillingTokenEnv is the environment variable holding a GitHub PAT (classic
	// `user` scope or fine-grained Account Plan:read) for the direct billing
	// API fallback. Defaults to GITHUB_BILLING_TOKEN.
	BillingTokenEnv string `yaml:"billingTokenEnv,omitempty" json:"billingTokenEnv,omitempty"`
	// IncludedUSD is the monthly GitHub Actions included dollar allowance used
	// by the direct billing API fallback. Defaults to 12.
	IncludedUSD float64 `yaml:"includedUSD,omitempty" json:"includedUSD,omitempty"`
	// HardLimitRatio is the fraction of IncludedUSD / IncludedMinutes at which
	// private-repo overflow stops for the rest of the month. Defaults to 0.9.
	HardLimitRatio float64 `yaml:"hardLimitRatio,omitempty" json:"hardLimitRatio,omitempty"`
	// IncludedMinutes is the monthly GitHub-hosted minute allowance used by
	// the last-resort workflow-job duration estimate. Defaults to 2000.
	IncludedMinutes float64 `yaml:"includedMinutes,omitempty" json:"includedMinutes,omitempty"`
	// HostedRatio is the fraction (0..1) of each HostedPeriod during which the
	// variable is proactively set to HostedValue even while the pool is keeping
	// up, under the same self-hosted-only, fleet-limit, and budget guards.
	// Zero disables the duty cycle (overflow-only).
	HostedRatio float64 `yaml:"hostedRatio,omitempty" json:"hostedRatio,omitempty"`
	// HostedPeriod is the duration of one duty-cycle window when HostedRatio > 0.
	// Defaults to 10m; when set, must be at least 1m.
	HostedPeriod time.Duration `yaml:"hostedPeriod,omitempty" json:"hostedPeriod,omitempty"`
}

// PoolScaleSetConfig names the Runner Scale Set that feeds one pool.
type PoolScaleSetConfig struct {
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	ID   int    `yaml:"id,omitempty" json:"id,omitempty"`
}

type BrokerConfig struct {
	GitHub GitHubConfig        `yaml:"github" json:"github"`
	Broker BrokerRuntimeConfig `yaml:"broker" json:"broker"`
	Pools  []PoolConfig        `yaml:"pools" json:"pools"`
}

type AllocationRequest struct {
	Pool                 PoolName      `json:"pool"`
	Backend              *BackendName  `json:"backend,omitempty"`
	JobTimeout           time.Duration `json:"job_timeout"`
	RegistrationTimeout  time.Duration `json:"registration_timeout,omitempty"`
	Tenant               string        `json:"tenant,omitempty"`
	PriorityClass        string        `json:"priority_class,omitempty"`
	Labels               []string      `json:"labels,omitempty"`
	RequiredCapabilities []string      `json:"required_capabilities,omitempty"`
	ExcludedCapabilities []string      `json:"excluded_capabilities,omitempty"`
	// WorkflowJobID is set only by the GitHub workflow_job webhook path; it is
	// not accepted from the public allocation API.
	WorkflowJobID int64 `json:"workflow_job_id,omitempty"`
	// TargetRepository ("owner/repo") is the repository that queued the job. It
	// is set only by the workflow_job webhook path and selects where the runner
	// registers when github.scope.type is owner.
	TargetRepository string `json:"target_repository,omitempty"`
}

type AllocationStatus struct {
	ID              string      `json:"allocation_id"`
	CorrelationID   string      `json:"correlation_id,omitempty"`
	Pool            PoolName    `json:"pool"`
	SelectedBackend BackendName `json:"selected_backend"`
	RunnerLabel     string      `json:"runner_label"`
	RequestedLabels []string    `json:"requested_labels,omitempty"`
	Tenant          string      `json:"tenant,omitempty"`
	PriorityClass   string      `json:"priority_class,omitempty"`
	// Subject/Repository/Owner bind the allocating OIDC principal for ownership checks.
	Subject    string    `json:"subject,omitempty"`
	Repository string    `json:"repository,omitempty"`
	Owner      string    `json:"owner,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
	// ReadyAt starts the registration window when provisioning succeeds.
	ReadyAt      *time.Time `json:"ready_at,omitempty"`
	RegisteredAt *time.Time `json:"registered_at,omitempty"`
	// FinishedAt is stamped by the state store the first time the allocation is
	// persisted in a terminal state. Retention pruning counts from it.
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ClaimedAt  *time.Time `json:"claimed_at,omitempty"`
	// IdleSince is when this allocation's runner was known to be online and
	// not running a job. It is cleared when a job is claimed.
	IdleSince  *time.Time         `json:"idle_since,omitempty"`
	ExpiresAt  time.Time          `json:"expires_at"`
	RetryAfter time.Time          `json:"retry_after,omitempty"`
	Attempts   int                `json:"attempts,omitempty"`
	State      AllocationState    `json:"state"`
	Error      string             `json:"error,omitempty"`
	Metadata   map[string]string  `json:"metadata,omitempty"`
	Request    *AllocationRequest `json:"request,omitempty"`
}

// Clone returns a copy that shares no mutable map or slice with s. Stores hand
// out clones so a sweeper reading Metadata (for example in a backend Cleanup)
// never races a writer updating the same allocation.
func (s AllocationStatus) Clone() AllocationStatus {
	if s.Metadata != nil {
		metadata := make(map[string]string, len(s.Metadata))
		for key, value := range s.Metadata {
			metadata[key] = value
		}
		s.Metadata = metadata
	}
	if s.RequestedLabels != nil {
		s.RequestedLabels = append([]string(nil), s.RequestedLabels...)
	}
	if s.Request != nil {
		request := *s.Request
		if request.Labels != nil {
			request.Labels = append([]string(nil), request.Labels...)
		}
		s.Request = &request
	}
	return s
}

func (s AllocationStatus) IsRegistered() bool {
	return s.RegisteredAt != nil && !s.RegisteredAt.IsZero()
}

func (s AllocationStatus) IsClaimed() bool {
	return s.ClaimedAt != nil && !s.ClaimedAt.IsZero()
}

// lookupFold returns the value for key in m, matching keys case-insensitively
// and ignoring surrounding whitespace so operator-written config keys such as
// "TeamA" or "Deploy" match normalized request identities.
func lookupFold(m map[string]int, key string) (int, bool) {
	if len(m) == 0 {
		return 0, false
	}
	key = strings.TrimSpace(key)
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			return v, true
		}
	}
	return 0, false
}

// Quota returns the hard tenant quota for tenant, matching keys case-insensitively.
func (f FairShareConfig) Quota(tenant string) (int, bool) {
	return lookupFold(f.Quotas, tenant)
}

// PriorityClassWeight returns the configured weight for class, matching keys case-insensitively.
func (f FairShareConfig) PriorityClassWeight(class string) (int, bool) {
	return lookupFold(f.PriorityClasses, class)
}

// ServesWebhookRepository reports whether the pool's webhookRepositories allow
// repository ("owner/repo").
func (p PoolConfig) ServesWebhookRepository(repository string) bool {
	if len(p.WebhookRepositories) == 0 {
		return true
	}
	repository = strings.TrimSpace(repository)
	owner, _, ok := strings.Cut(repository, "/")
	if !ok {
		return false
	}
	for _, entry := range p.WebhookRepositories {
		entry = strings.TrimSpace(entry)
		if strings.EqualFold(entry, repository) {
			return true
		}
		if prefix, found := strings.CutSuffix(entry, "/*"); found && strings.EqualFold(prefix, owner) {
			return true
		}
	}
	return false
}
