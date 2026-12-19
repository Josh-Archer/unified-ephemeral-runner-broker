package config

import (
	"fmt"
	"math"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

const (
	tierFailureModePassThrough = "pass-through-round-robin"
	tierFailureModeBlock       = "block"
	tierFailureModeFallback    = "fallback-backends"

	tierActionObserveOnly  = "observe-only"
	tierActionDeprioritize = "deprioritize"
	tierActionDisable      = "disable"

	tierCombineMostRestrictive = "most-restrictive"
)

// validateAll checks the whole config and returns the first problem.
// Pool-scoped failures name the pool as pools[<name>] and, when the
// failure is inside one backend, pools[<name>].backends[<backend>].
// Partition turns those into disabled pools. Process-wide failures
// (state store, auth, broker-level settings) stay fatal.
func validateAll(cfg model.BrokerConfig) error {
	if cfg.Broker.MaxConcurrentRunners < 0 {
		return fmt.Errorf("broker.maxConcurrentRunners must be non-negative")
	}
	if err := validateStateStore(cfg.Broker.StateStore); err != nil {
		return err
	}
	if err := validateHA(cfg.Broker); err != nil {
		return err
	}
	if err := validateAdmissionQueue(cfg.Broker.Queue); err != nil {
		return err
	}
	if err := validateTierRouting(cfg); err != nil {
		return err
	}
	if err := validateLiveCapacity(cfg.Broker.LiveCapacity); err != nil {
		return err
	}
	if err := validateQualityAware(cfg.Broker.QualityAware); err != nil {
		return err
	}
	if err := validateARCFirst(cfg.Broker.ARCFirst); err != nil {
		return err
	}
	if err := validateWebhooks(cfg.Broker.Webhooks); err != nil {
		return err
	}
	if err := validateAPIWorkflowAdmission(cfg); err != nil {
		return err
	}
	if err := validateOIDCIssuers(cfg.Broker.API.OIDCIssuers); err != nil {
		return err
	}
	if err := validateWebhookLabels(cfg); err != nil {
		return err
	}
	if err := validateReconcileRepositories(cfg.Broker.GitHubWebhook); err != nil {
		return err
	}
	if err := validateScaleSetListener(cfg); err != nil {
		return err
	}
	if err := validateBackendBudgets(cfg); err != nil {
		return err
	}
	if err := validateRollingDayStartGroups(cfg); err != nil {
		return err
	}
	for _, pool := range cfg.Pools {
		if pool.Backends[model.BackendAzureContainerAppsJobs].Enabled {
			return fmt.Errorf("pool %s backend %s: activation requires a verified subscription-wide Consumption free-tier ledger that reserves vCPU and GiB seconds before start", pool.Name, model.BackendAzureContainerAppsJobs)
		}
		if pool.Backends[model.BackendGCPCloudBuild].Enabled {
			return fmt.Errorf("pool %s backend %s: activation requires a verified per-billing-account free-tier ledger and provider adapter", pool.Name, model.BackendGCPCloudBuild)
		}
	}
	if err := validateWarmPools(cfg); err != nil {
		return err
	}
	if err := validateRunnerRegistration(cfg); err != nil {
		return err
	}
	if err := validatePerRepositoryScope(cfg); err != nil {
		return err
	}
	if err := validateManagedAzureVM(cfg); err != nil {
		return err
	}
	if err := validateKubernetesBackends(cfg); err != nil {
		return err
	}
	if err := validateSizeClasses(cfg); err != nil {
		return err
	}
	if err := validatePoolRouting(cfg); err != nil {
		return err
	}
	if err := validateFairShare(cfg); err != nil {
		return err
	}
	if err := validateRegistrationTimeoutAndBackendLimits(cfg); err != nil {
		return err
	}
	if err := validateHostedOverflow(cfg); err != nil {
		return err
	}
	return nil
}

func validatePoolRouting(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		switch pool.EffectiveRoutingMode() {
		case model.RoutingRoundRobin:
		case model.RoutingOverflow:
			// Under overflow, scheduler: weighted-round-robin (alone or as the
			// fair-share tie-breaker) expands each backend into weight ring slots
			// on every reservation, so the weight needs the same bound.
			if strings.EqualFold(strings.TrimSpace(pool.Scheduler), weightedRoundRobinScheduler) {
				if err := validateBackendWeights(pool, "with scheduler "+weightedRoundRobinScheduler); err != nil {
					return err
				}
			}
		case model.RoutingPercentage:
			if err := validateBackendWeights(pool, "in percentage mode"); err != nil {
				return err
			}
		default:
			return fmt.Errorf("pools[%s].routingMode must be overflow, round-robin, or percentage", pool.Name)
		}
	}
	return nil
}

// weightedRoundRobinScheduler matches scheduler.NameWeightedRoundRobin. The
// config package cannot import scheduler, so the name is repeated here.
const weightedRoundRobinScheduler = "weighted-round-robin"

// validateBackendWeights bounds backend weights wherever the scheduler expands
// them into a rotation ring: an unbounded weight allocates that many ring slots
// per reservation.
func validateBackendWeights(pool model.PoolConfig, where string) error {
	names := make([]string, 0, len(pool.Backends))
	for name := range pool.Backends {
		names = append(names, string(name))
	}
	sort.Strings(names)
	for _, name := range names {
		weight := pool.Backends[model.BackendName(name)].Weight
		if weight < 0 || weight > model.MaxPercentageWeight {
			return fmt.Errorf("pools[%s].backends[%s].weight must be between 0 and %d %s (0 defaults to 1)", pool.Name, name, model.MaxPercentageWeight, where)
		}
	}
	return nil
}

var rollingDayStartGroupName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validateRollingDayStartGroups(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		var group string
		var limit int
		for name, target := range pool.Backends {
			rate := target.RateLimit
			if rate.RollingDayStartGroup == "" {
				continue
			}
			prefix := fmt.Sprintf("pools[%s].backends[%s].rateLimit.rollingDayStartGroup", pool.Name, name)
			if !rollingDayStartGroupName.MatchString(rate.RollingDayStartGroup) {
				return fmt.Errorf("%s must be a lowercase DNS label", prefix)
			}
			if rate.RollingDayStarts <= 0 {
				return fmt.Errorf("%s requires positive rollingDayStarts", prefix)
			}
			if target.Driver != "" || !model.IsServerlessBackend(name) || target.WarmMin != 0 || target.WarmMax != 0 || target.WarmSchedule != nil {
				return fmt.Errorf("%s requires a cold-only cloud jobs or functions backend", prefix)
			}
			if normalizeStringDefault(cfg.Broker.StateStore.Type, "memory") != "file" {
				return fmt.Errorf("%s requires broker.stateStore.type=file", prefix)
			}
			if group != "" && (group != rate.RollingDayStartGroup || limit != rate.RollingDayStarts) {
				return fmt.Errorf("%s must use one group and the same rollingDayStarts for all members", prefix)
			}
			group, limit = rate.RollingDayStartGroup, rate.RollingDayStarts
		}
		if group == "" {
			continue
		}
		if pool.HostedOverflow != nil && pool.HostedOverflow.Enabled {
			return fmt.Errorf("pools[%s] cannot combine a shared rolling launch cap with hostedOverflow", pool.Name)
		}
		for name, target := range pool.Backends {
			if !target.Enabled || model.IsKubernetesFamily(name, target) || name == model.BackendDesktop {
				continue
			}
			if target.RateLimit.RollingDayStartGroup != group {
				return fmt.Errorf("pools[%s].backends[%s] must join shared rolling launch group %q or be disabled", pool.Name, name, group)
			}
		}
	}
	return nil
}

func validateRegistrationTimeoutAndBackendLimits(cfg model.BrokerConfig) error {
	if cfg.Broker.RegistrationTimeout < 0 {
		return fmt.Errorf("broker.registrationTimeout must not be negative")
	}
	for backendName, limit := range cfg.Broker.BackendLimits {
		if limit < 0 {
			return fmt.Errorf("broker.backendLimits[%s] must not be negative", backendName)
		}
	}
	for _, pool := range cfg.Pools {
		if pool.RegistrationTimeout < 0 {
			return fmt.Errorf("pools[%s].registrationTimeout must not be negative", pool.Name)
		}
		for backendName, bCfg := range pool.Backends {
			if bCfg.RegistrationTimeout < 0 {
				return fmt.Errorf("pools[%s].backends[%s].registrationTimeout must not be negative", pool.Name, backendName)
			}
			if bCfg.CrossPoolMaxRunners < 0 {
				return fmt.Errorf("pools[%s].backends[%s].crossPoolMaxRunners must not be negative", pool.Name, backendName)
			}
			if bCfg.CapacityGroupMax < 0 {
				return fmt.Errorf("pools[%s].backends[%s].capacityGroupMax must not be negative", pool.Name, backendName)
			}
		}
	}
	return nil
}

func validateARCFirst(cfg model.ARCFirstConfig) error {
	if cfg.SaturationWait < 0 {
		return fmt.Errorf("broker.arcFirst.saturationWait must not be negative")
	}
	if cfg.PollInterval < 0 {
		return fmt.Errorf("broker.arcFirst.pollInterval must not be negative")
	}
	return nil
}

var supportedWebhookEvents = map[string]struct{}{
	"ready":       {},
	"failed":      {},
	"expired":     {},
	"completed":   {},
	"canceled":    {},
	"cancelled":   {}, // alias for canceled
	"quarantined": {},
}

func validateWebhooks(cfg model.WebhooksConfig) error {
	if cfg.Timeout < 0 {
		return fmt.Errorf("broker.webhooks.timeout must not be negative")
	}
	if cfg.MaxAttempts < 0 {
		return fmt.Errorf("broker.webhooks.maxAttempts must not be negative")
	}
	if cfg.InitialBackoff < 0 {
		return fmt.Errorf("broker.webhooks.initialBackoff must not be negative")
	}
	if cfg.MaxBackoff < 0 {
		return fmt.Errorf("broker.webhooks.maxBackoff must not be negative")
	}
	if !cfg.Enabled {
		return nil
	}
	if len(cfg.Endpoints) == 0 {
		return fmt.Errorf("broker.webhooks.endpoints is required when webhooks are enabled")
	}
	for i, endpoint := range cfg.Endpoints {
		if strings.TrimSpace(endpoint.URL) == "" {
			return fmt.Errorf("broker.webhooks.endpoints[%d].url is required", i)
		}
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(endpoint.URL)), "http://") &&
			!strings.HasPrefix(strings.ToLower(strings.TrimSpace(endpoint.URL)), "https://") {
			return fmt.Errorf("broker.webhooks.endpoints[%d].url must be an http(s) URL", i)
		}
		hasInline := strings.TrimSpace(endpoint.SigningSecret) != ""
		hasRef := strings.TrimSpace(endpoint.SigningSecretRef) != ""
		if !hasInline && !hasRef {
			return fmt.Errorf("broker.webhooks.endpoints[%d] requires signingSecret or signingSecretRef", i)
		}
		for _, event := range endpoint.Events {
			normalized := strings.ToLower(strings.TrimSpace(event))
			if normalized == "" {
				continue
			}
			// Accept bare names and allocation.<name> forms.
			normalized = strings.TrimPrefix(normalized, "allocation.")
			if _, ok := supportedWebhookEvents[normalized]; !ok {
				return fmt.Errorf("broker.webhooks.endpoints[%d].events contains unsupported event %q", i, event)
			}
		}
	}
	return nil
}

func validateBackendBudgets(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		for backendName, backendCfg := range pool.Backends {
			if err := validateBudgetConfig(pool.Name, backendName, backendCfg.Budget); err != nil {
				return err
			}
			if backendCfg.CostClass < 0 {
				return fmt.Errorf("pools[%s].backends[%s].costClass must not be negative", pool.Name, backendName)
			}
			estimate := backendCfg.EstimatedCostPerAllocation
			if estimate < 0 || math.IsNaN(estimate) || math.IsInf(estimate, 0) {
				return fmt.Errorf("pools[%s].backends[%s].estimatedCostPerAllocation must be a finite number that is not negative", pool.Name, backendName)
			}
		}
	}
	return nil
}

func validateBudgetConfig(pool model.PoolName, backend model.BackendName, budget model.BudgetConfig) error {
	if !budget.Enabled {
		return nil
	}
	prefix := fmt.Sprintf("pools[%s].backends[%s].budget", pool, backend)
	if budget.MaxAllocationsDaily < 0 {
		return fmt.Errorf("%s.maxAllocationsDaily must not be negative", prefix)
	}
	if budget.MaxAllocationsMonthly < 0 {
		return fmt.Errorf("%s.maxAllocationsMonthly must not be negative", prefix)
	}
	if budget.MaxAllocationsDaily == 0 && budget.MaxAllocationsMonthly == 0 {
		return fmt.Errorf("%s requires maxAllocationsDaily and/or maxAllocationsMonthly when enabled", prefix)
	}
	return nil
}

func validateWarmPools(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		for name, backendCfg := range pool.Backends {
			if err := validateWarmBackendConfig(string(pool.Name), string(name), backendCfg); err != nil {
				return err
			}
			if err := validateAlwaysOnWarmPolicy(pool.Name, name, backendCfg); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateAlwaysOnWarmPolicy refuses warmMin/warmMax > 0 on backends that
// cannot hold an idle registered runner. Scheduled pre-warm of serverless
// backends is intentionally not started here; a later change can add it.
func validateAlwaysOnWarmPolicy(pool model.PoolName, name model.BackendName, cfg model.BackendConfig) error {
	if cfg.WarmMin <= 0 && cfg.WarmMax <= 0 {
		return nil
	}
	if model.AllowsAlwaysOnWarm(name, cfg) {
		return nil
	}
	prefix := fmt.Sprintf("pools[%s].backends[%s]", pool, name)
	switch {
	case model.IsServerlessBackend(name):
		return fmt.Errorf("%s: warm runners are not supported for serverless backend %s; always-on warm pools are refused", prefix, name)
	case name == model.BackendAzureVM && cfg.AzureVM != nil:
		return fmt.Errorf("%s: warm runners are not supported for managed azure-vm; named physical machines are leased, not launched, and a warm reservation would double-count them", prefix)
	case name == model.BackendAzureVM:
		return fmt.Errorf("%s: warm runners are not supported for static-label azure-vm; set secretRef to an ephemeral VM launcher (the same contract as ec2 and gce) or keep warmMin and warmMax at 0", prefix)
	default:
		// desktop and unknown names stay non-provisionable without a hard
		// error so an unused warm field cannot take a pool down.
		return nil
	}
}

// validatePerRepositoryScope checks github.scope.type owner. Warm runners
// register before any job names a repository, so they need the default
// github.scope.repository to register on.
func validatePerRepositoryScope(cfg model.BrokerConfig) error {
	scope := cfg.GitHub.Scope
	if !scope.IsPerRepository() {
		return nil
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if scope.HasDefaultRepository() {
		return nil
	}
	for _, pool := range cfg.Pools {
		for name, backendCfg := range pool.Backends {
			if !backendCfg.Enabled {
				continue
			}
			if backendCfg.WarmMin > 0 || backendCfg.WarmMax > 0 || backendCfg.WarmSchedule != nil {
				return fmt.Errorf("pools[%s].backends[%s]: warm runners with github.scope.type=%q need github.scope.repository, the repository they register on before a job names one", pool.Name, name, model.GitHubScopeOwner)
			}
		}
	}
	return nil
}

// validateRunnerRegistration checks backends[].registration. Only external
// dispatch backends have a choice, and jit needs the broker's GitHub
// credential because the broker registers the runner.
func validateRunnerRegistration(cfg model.BrokerConfig) error {
	external := map[model.BackendName]bool{
		model.BackendCodeBuild: true, model.BackendLambda: true, model.BackendCloudRun: true,
		model.BackendAzureFunctions: true, model.BackendAzureContainerAppsJobs: true, model.BackendAzureVM: true,
		model.BackendEC2: true, model.BackendGCE: true,
	}
	for _, pool := range cfg.Pools {
		for name, backendCfg := range pool.Backends {
			prefix := fmt.Sprintf("pools[%s].backends[%s]", pool.Name, name)
			switch backendCfg.Registration {
			case "":
				continue
			case model.RunnerRegistrationLauncher, model.RunnerRegistrationJIT:
			default:
				return fmt.Errorf("%s.registration: unsupported value %q (use %q or %q)", prefix, backendCfg.Registration, model.RunnerRegistrationLauncher, model.RunnerRegistrationJIT)
			}
			if !external[name] || backendCfg.Driver != "" {
				return fmt.Errorf("%s.registration applies only to external dispatch backends", prefix)
			}
			if backendCfg.Registration != model.RunnerRegistrationJIT || !backendCfg.Enabled {
				continue
			}
			if backendCfg.AzureVM != nil || strings.TrimSpace(backendCfg.SecretRef) == "" {
				return fmt.Errorf("%s.registration=%q needs a dispatch secretRef; managed and static-label runners are already registered", prefix, model.RunnerRegistrationJIT)
			}
			if strings.TrimSpace(cfg.GitHub.Auth.SecretRef) == "" {
				return fmt.Errorf("%s.registration=%q: github.auth.secretRef is required; the broker registers these runners", prefix, model.RunnerRegistrationJIT)
			}
		}
	}
	// One azure-vm adapter serves every pool. A managed pool keeps it on the
	// lease adapter, which never sends a dispatch request.
	managed, jitPool := false, model.PoolName("")
	for _, pool := range cfg.Pools {
		target, ok := pool.Backends[model.BackendAzureVM]
		if !ok {
			continue
		}
		managed = managed || target.AzureVM != nil
		if target.Enabled && target.Registration == model.RunnerRegistrationJIT {
			jitPool = pool.Name
		}
	}
	if managed && jitPool != "" {
		return fmt.Errorf("pools[%s].backends[%s].registration=%q cannot be combined with a managed azureVM pool", jitPool, model.BackendAzureVM, model.RunnerRegistrationJIT)
	}
	return nil
}

// validateKubernetesBackends checks the runner pod settings of enabled
// kubernetes backends. The broker registers their runners itself, so it needs
// github.auth.secretRef.
func validateKubernetesBackends(cfg model.BrokerConfig) error {
	aliases := map[model.BackendName]model.BackendConfig{}
	guardedTargets := map[model.BackendName]model.BackendConfig{}
	validName := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	builtin := map[model.BackendName]bool{model.BackendARC: true, model.BackendKubernetes: true, model.BackendCodeBuild: true, model.BackendLambda: true, model.BackendCloudRun: true, model.BackendAzureFunctions: true, model.BackendAzureContainerAppsJobs: true, model.BackendAzureVM: true, model.BackendEC2: true, model.BackendGCE: true, model.BackendDesktop: true}
	for _, pool := range cfg.Pools {
		for name, backendCfg := range pool.Backends {
			prefix := fmt.Sprintf("pools[%s].backends[%s]", pool.Name, name)
			if backendCfg.Driver != "" {
				if backendCfg.Driver != "kubernetes" {
					return fmt.Errorf("%s.driver: unsupported driver %q", prefix, backendCfg.Driver)
				}
				if (builtin[name] && name != model.BackendARC) || !validName.MatchString(string(name)) {
					return fmt.Errorf("%s.driver requires a unique non-builtin DNS label backend name", prefix)
				}
				if backendCfg.MaxRunners <= 0 || backendCfg.CrossPoolMaxRunners <= 0 {
					return fmt.Errorf("%s requires positive maxRunners and crossPoolMaxRunners", prefix)
				}
				if old, ok := aliases[name]; ok && (old.Driver != backendCfg.Driver || old.CrossPoolMaxRunners != backendCfg.CrossPoolMaxRunners || !reflect.DeepEqual(old.Kubernetes, backendCfg.Kubernetes)) {
					return fmt.Errorf("%s must use the same driver, kubernetes target and crossPoolMaxRunners in every pool", prefix)
				}
				aliases[name] = backendCfg
			}
			if name != model.BackendKubernetes && backendCfg.Driver != "kubernetes" {
				if backendCfg.Kubernetes != nil {
					return fmt.Errorf("%s.kubernetes requires driver: kubernetes", prefix)
				}
				continue
			}
			if !backendCfg.Enabled {
				continue
			}
			kcfg := backendCfg.Kubernetes
			if kcfg == nil {
				return fmt.Errorf("%s.kubernetes is required when the backend is enabled", prefix)
			}
			if kcfg.DeadlineGrace < 0 {
				return fmt.Errorf("%s.kubernetes.deadlineGrace must not be negative", prefix)
			}
			if strings.TrimSpace(cfg.GitHub.Auth.SecretRef) == "" {
				return fmt.Errorf("%s: github.auth.secretRef is required; the broker registers these runners", prefix)
			}
			if guard := kcfg.NodeGuard; guard != nil {
				guardedTargets[name] = backendCfg
				if guard.NodeName == "" || len(guard.NodeName) > 253 || strings.ContainsAny(guard.NodeName, "/ ") || len(guard.RequiredLabels) == 0 {
					return fmt.Errorf("%s.kubernetes.nodeGuard requires a nodeName and requiredLabels", prefix)
				}
				for key, value := range guard.RequiredLabels {
					if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
						return fmt.Errorf("%s.kubernetes.nodeGuard requiredLabels must be nonempty", prefix)
					}
				}
				if nodeName, present := kcfg.PodSpec["nodeName"]; present && nodeName != "" {
					return fmt.Errorf("%s.kubernetes.podSpec.nodeName bypasses guarded scheduler admission", prefix)
				}
				if selector, present := kcfg.PodSpec["nodeSelector"]; present {
					mapping, ok := selector.(map[string]any)
					if !ok {
						return fmt.Errorf("%s.kubernetes.podSpec.nodeSelector must be a mapping", prefix)
					}
					for key, want := range guard.RequiredLabels {
						if value, exists := mapping[key]; exists && value != want {
							return fmt.Errorf("%s.kubernetes.podSpec.nodeSelector conflicts with guard label %s", prefix, key)
						}
					}
				}
			}
			if raw, present := kcfg.PodSpec["containers"]; present {
				containers, ok := raw.([]any)
				if !ok {
					return fmt.Errorf("%s.kubernetes.podSpec.containers must be a list", prefix)
				}
				for index, rawContainer := range containers {
					if _, ok := rawContainer.(map[string]any); !ok {
						return fmt.Errorf("%s.kubernetes.podSpec.containers[%d] must be a mapping", prefix, index)
					}
				}
			}
		}
	}
	// A guarded target has one physical node admission contract. Mixing an
	// unguarded pool or different pod placement under the same key would make
	// the global capacity snapshot depend on pool order.
	for _, pool := range cfg.Pools {
		for name, target := range pool.Backends {
			if guarded, ok := guardedTargets[name]; ok && target.Enabled && !reflect.DeepEqual(guarded.Kubernetes, target.Kubernetes) {
				return fmt.Errorf("backend %s must use the same guarded kubernetes target in every enabled pool", name)
			}
		}
	}
	// An alias must never silently resolve to a different driver in another pool.
	for _, pool := range cfg.Pools {
		for name, target := range pool.Backends {
			if alias, ok := aliases[name]; ok && target.Driver != alias.Driver {
				return fmt.Errorf("backend %s has inconsistent drivers across pools", name)
			}
		}
	}
	return nil
}

func validateWarmBackendConfig(pool, backend string, cfg model.BackendConfig) error {
	if cfg.WarmMin < 0 {
		return fmt.Errorf("pools[%s].backends[%s].warmMin must not be negative", pool, backend)
	}
	if cfg.WarmMax < 0 {
		return fmt.Errorf("pools[%s].backends[%s].warmMax must not be negative", pool, backend)
	}
	if cfg.WarmTTL < 0 {
		return fmt.Errorf("pools[%s].backends[%s].warmTTL must not be negative", pool, backend)
	}
	if cfg.WarmSchedule == nil {
		return nil
	}
	tz := strings.TrimSpace(cfg.WarmSchedule.Timezone)
	if tz != "" && !strings.EqualFold(tz, "UTC") && !strings.EqualFold(tz, "Local") {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("pools[%s].backends[%s].warmSchedule.timezone %q is invalid: %w", pool, backend, tz, err)
		}
	}
	for i, window := range cfg.WarmSchedule.Windows {
		if err := validateWarmWindow(pool, backend, i, window); err != nil {
			return err
		}
	}
	return nil
}

func validateWarmWindow(pool, backend string, index int, window model.WarmWindowConfig) error {
	prefix := fmt.Sprintf("pools[%s].backends[%s].warmSchedule.windows[%d]", pool, backend, index)
	if strings.TrimSpace(window.Start) == "" {
		return fmt.Errorf("%s.start is required", prefix)
	}
	if strings.TrimSpace(window.End) == "" {
		return fmt.Errorf("%s.end is required", prefix)
	}
	if err := validateClock(window.Start); err != nil {
		return fmt.Errorf("%s.start: %w", prefix, err)
	}
	if err := validateClock(window.End); err != nil {
		return fmt.Errorf("%s.end: %w", prefix, err)
	}
	for _, day := range window.Days {
		if !isWeekdayToken(day) {
			return fmt.Errorf("%s.days contains unsupported weekday %q", prefix, day)
		}
	}
	if window.WarmMin != nil && *window.WarmMin < 0 {
		return fmt.Errorf("%s.warmMin must not be negative", prefix)
	}
	if window.WarmMax != nil && *window.WarmMax < 0 {
		return fmt.Errorf("%s.warmMax must not be negative", prefix)
	}
	return nil
}

func validateClock(value string) error {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return fmt.Errorf("expected HH:MM or HH:MM:SS")
	}
	var hour, minute int
	if _, err := fmt.Sscanf(parts[0], "%d", &hour); err != nil || hour < 0 || hour > 23 {
		return fmt.Errorf("invalid hour")
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &minute); err != nil || minute < 0 || minute > 59 {
		return fmt.Errorf("invalid minute")
	}
	if len(parts) == 3 {
		var second int
		if _, err := fmt.Sscanf(parts[2], "%d", &second); err != nil || second < 0 || second > 59 {
			return fmt.Errorf("invalid second")
		}
	}
	return nil
}

func isWeekdayToken(day string) bool {
	switch strings.ToLower(strings.TrimSpace(day)) {
	case "monday", "mon", "tuesday", "tue", "tues", "wednesday", "wed",
		"thursday", "thu", "thur", "thurs", "friday", "fri", "saturday", "sat",
		"sunday", "sun":
		return true
	default:
		return false
	}
}

func validateLiveCapacity(cfg model.LiveCapacityConfig) error {
	if !cfg.Enabled {
		return nil
	}
	switch normalizeStringDefault(cfg.FailureMode, "pass-through") {
	case "pass-through", "block", "block-stale", "fail-closed":
	default:
		return fmt.Errorf("broker.liveCapacity.failureMode %q is not supported", cfg.FailureMode)
	}
	if cfg.RefreshInterval < 0 {
		return fmt.Errorf("broker.liveCapacity.refreshInterval must not be negative")
	}
	if cfg.StaleAfter < 0 {
		return fmt.Errorf("broker.liveCapacity.staleAfter must not be negative")
	}
	if cfg.ProbeTimeout < 0 {
		return fmt.Errorf("broker.liveCapacity.probeTimeout must not be negative")
	}
	return nil
}

func validateQualityAware(cfg model.QualityAwareConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Window < 0 {
		return fmt.Errorf("broker.qualityAware.window must not be negative")
	}
	if cfg.MinSamples < 0 {
		return fmt.Errorf("broker.qualityAware.minSamples must not be negative")
	}
	w := cfg.Weights
	if w.FreeSlots < 0 || w.SuccessRate < 0 || w.Latency < 0 || w.CapacityErrors < 0 {
		return fmt.Errorf("broker.qualityAware.weights values must not be negative")
	}
	return nil
}

func validateHA(cfg model.BrokerRuntimeConfig) error {
	if cfg.HA.LeaseTTL < 0 {
		return fmt.Errorf("broker.ha.leaseTTL must not be negative")
	}
	return nil
}

// HAEnabled reports whether leader election and shared coordination should run.
func HAEnabled(cfg model.BrokerRuntimeConfig) bool {
	if cfg.HA.Enabled != nil {
		return *cfg.HA.Enabled
	}
	return normalizeStringDefault(cfg.StateStore.Type, "memory") == "postgres"
}

func validateStateStore(cfg model.StateStoreConfig) error {
	switch normalizeStringDefault(cfg.Type, "memory") {
	case "memory":
		return nil
	case "file":
		if strings.TrimSpace(cfg.Path) == "" {
			return fmt.Errorf("broker.stateStore.path is required when type is file")
		}
		return nil
	case "postgres":
		// DSN may come from env at runtime; require either inline DSN or a non-empty env name.
		if strings.TrimSpace(cfg.DSN) == "" && strings.TrimSpace(cfg.DSNEnv) == "" {
			// Empty DSNEnv still defaults to UECB_STATE_STORE_DSN in the store package.
			return nil
		}
		return nil
	default:
		return fmt.Errorf("broker.stateStore.type %q is not supported", cfg.Type)
	}
}

// ValidateReplicaSafety rejects multi-replica deployments that use process-local state.
// expectedReplicas comes from the UECB_REPLICAS environment variable (set by the chart).
func ValidateReplicaSafety(cfg model.BrokerConfig, expectedReplicas int) error {
	if expectedReplicas <= 1 {
		return nil
	}
	for _, pool := range cfg.Pools {
		if pool.Backends[model.BackendAzureVM].AzureVM != nil {
			return fmt.Errorf("managed azure-vm requires exactly one broker replica")
		}
	}
	storeType := normalizeStringDefault(cfg.Broker.StateStore.Type, "memory")
	switch storeType {
	case "postgres":
		return nil
	default:
		return fmt.Errorf("broker replicas=%d is unsafe with process-local stateStore.type %q; use type postgres for multi-replica HA, or set replicas to 1", expectedReplicas, storeType)
	}
}

func validateAdmissionQueue(cfg model.AdmissionQueueConfig) error {
	if cfg.RetryAfter < 0 {
		return fmt.Errorf("broker.queue.retryAfter must not be negative")
	}
	if cfg.MaxAttempts < 0 {
		return fmt.Errorf("broker.queue.maxAttempts must not be negative")
	}
	return nil
}

func validateTierRouting(cfg model.BrokerConfig) error {
	tierCfg := cfg.Broker.TierRouting
	for name, checks := range tierCfg.BackendAdmissionChecks {
		field := fmt.Sprintf("broker.tierRouting.backendAdmissionChecks.%s", name)
		known := false
		for _, pool := range cfg.Pools {
			if _, ok := pool.Backends[name]; ok {
				known = true
				break
			}
		}
		if !known || len(checks) == 0 {
			return fmt.Errorf("%s requires a configured backend and at least one check", field)
		}
		seen := make(map[string]bool, len(checks))
		for _, check := range checks {
			label := strings.TrimSpace(check.Name)
			if label == "" || label != check.Name || strings.TrimSpace(check.Query) == "" || seen[label] {
				return fmt.Errorf("%s requires unique, nonempty check names and queries", field)
			}
			seen[label] = true
		}
	}
	for _, pool := range cfg.Pools {
		for name, backend := range pool.Backends {
			if strings.TrimSpace(backend.FreshPressureQuery) == "" && len(tierCfg.BackendAdmissionChecks[name]) == 0 {
				continue
			}
			if !tierCfg.Enabled || strings.TrimSpace(tierCfg.Prometheus.URL) == "" || backend.WarmMin != 0 || backend.WarmMax != 0 || backend.WarmSchedule != nil {
				return fmt.Errorf("pools.%s.backends.%s.freshPressureQuery/backendAdmissionChecks requires enabled Prometheus tier routing and a cold-only backend", pool.Name, name)
			}
		}
	}
	if len(tierCfg.RunnerLimits) > 0 && !tierCfg.Enabled {
		return fmt.Errorf("broker.tierRouting.runnerLimits requires tierRouting.enabled")
	}
	if !tierCfg.Enabled && !hasTierRules(cfg) {
		return nil
	}

	failureMode := normalizeStringDefault(tierCfg.FailureMode, tierFailureModePassThrough)
	switch failureMode {
	case tierFailureModePassThrough, tierFailureModeBlock, tierFailureModeFallback:
	default:
		return fmt.Errorf("broker.tierRouting.failureMode %q is not supported", tierCfg.FailureMode)
	}

	if tierCfg.RefreshInterval < 0 {
		return fmt.Errorf("broker.tierRouting.refreshInterval must not be negative")
	}
	if tierCfg.StaleAfter < 0 {
		return fmt.Errorf("broker.tierRouting.staleAfter must not be negative")
	}
	if tierCfg.Prometheus.Timeout < 0 {
		return fmt.Errorf("broker.tierRouting.prometheus.timeout must not be negative")
	}

	if failureMode == tierFailureModeFallback {
		if len(tierCfg.FallbackBackends) == 0 {
			return fmt.Errorf("broker.tierRouting.fallbackBackends is required when failureMode is %q", tierFailureModeFallback)
		}
		for _, backendName := range tierCfg.FallbackBackends {
			if !backendNameConfigured(cfg, backendName) {
				return fmt.Errorf("broker.tierRouting.fallbackBackends includes unknown backend %q", backendName)
			}
		}
	}

	for ref, provider := range tierCfg.Providers {
		if strings.TrimSpace(ref) == "" {
			return fmt.Errorf("broker.tierRouting.providers includes an empty provider ref")
		}
		switch normalizeString(provider.Provider) {
		case "aws", "azure", "gcp":
		default:
			return fmt.Errorf("broker.tierRouting.providers.%s.provider %q is not supported", ref, provider.Provider)
		}
		if strings.TrimSpace(provider.Mode) == "" {
			return fmt.Errorf("broker.tierRouting.providers.%s.mode is required", ref)
		}
	}

	for name, limit := range tierCfg.RunnerLimits {
		prefix := fmt.Sprintf("broker.tierRouting.runnerLimits.%s", name)
		if !backendNameConfigured(cfg, name) {
			return fmt.Errorf("%s refers to an unknown backend", prefix)
		}
		if strings.TrimSpace(tierCfg.Prometheus.URL) == "" || strings.TrimSpace(limit.UsageQuery) == "" || len(limit.Steps) == 0 {
			return fmt.Errorf("%s requires a prometheus URL, usageQuery and steps", prefix)
		}
		for i, step := range limit.Steps {
			if !(0 < step.RecoverBelow && step.RecoverBelow < step.At && step.At <= 1) || step.MaxRunners <= 0 {
				return fmt.Errorf("%s.steps[%d] requires 0 < recoverBelow < at <= 1 and positive maxRunners", prefix, i)
			}
			if i > 0 {
				prev := limit.Steps[i-1]
				if step.At <= prev.At || step.RecoverBelow <= prev.RecoverBelow || step.MaxRunners >= prev.MaxRunners {
					return fmt.Errorf("%s.steps[%d] must increase both thresholds and decrease maxRunners", prefix, i)
				}
			}
		}
	}

	for index, rule := range tierCfg.ProviderRules {
		if err := validateProviderTierRule(cfg, tierCfg, index, rule); err != nil {
			return err
		}
	}

	for _, pool := range cfg.Pools {
		for backendName, backendCfg := range pool.Backends {
			for index, rule := range backendCfg.TierRules {
				if err := validateTierRule(tierCfg, pool.Name, backendName, index, rule); err != nil {
					return err
				}
			}
		}
		if pool.HostedOverflow != nil {
			for index, rule := range pool.HostedOverflow.BudgetRules {
				if err := validateTierRule(tierCfg, pool.Name, model.HostedOverflowBudgetBackend, index, rule); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateProviderTierRule(cfg model.BrokerConfig, tierCfg model.TierRoutingConfig, index int, rule model.ProviderTierRuleConfig) error {
	prefix := fmt.Sprintf("broker.tierRouting.providerRules[%d]", index)
	if strings.TrimSpace(rule.ProviderRef) == "" {
		return fmt.Errorf("%s.providerRef is required", prefix)
	}
	if _, ok := tierCfg.Providers[rule.ProviderRef]; !ok {
		return fmt.Errorf("%s.providerRef %q does not match a configured provider", prefix, rule.ProviderRef)
	}
	if len(rule.Backends) > 0 {
		for _, backendName := range rule.Backends {
			if !backendNameConfigured(cfg, backendName) {
				return fmt.Errorf("%s.backends includes unknown backend %q", prefix, backendName)
			}
		}
	}
	return validateTierRule(tierCfg, "", "", index, model.TierRuleConfig{
		Name:               rule.Name,
		ProviderRef:        rule.ProviderRef,
		UsageQuery:         rule.UsageQuery,
		BurnRateQuery:      rule.BurnRateQuery,
		SoftLimitRatio:     rule.SoftLimitRatio,
		HardLimitRatio:     rule.HardLimitRatio,
		MinRemainingCredit: rule.MinRemainingCredit,
		ProjectionWindow:   rule.ProjectionWindow,
		Action:             rule.Action,
	})
}

func validateTierRule(tierCfg model.TierRoutingConfig, pool model.PoolName, backend model.BackendName, index int, rule model.TierRuleConfig) error {
	prefix := fmt.Sprintf("pools[%s].backends[%s].tierRules[%d]", pool, backend, index)
	action := normalizeStringDefault(rule.Action, tierActionDisable)
	switch action {
	case tierActionObserveOnly, tierActionDeprioritize, tierActionDisable:
	default:
		return fmt.Errorf("%s.action %q is not supported", prefix, rule.Action)
	}

	combine := normalizeStringDefault(rule.Combine, tierCombineMostRestrictive)
	if combine != tierCombineMostRestrictive {
		return fmt.Errorf("%s.combine %q is not supported", prefix, rule.Combine)
	}

	if rule.SoftLimitRatio < 0 || rule.SoftLimitRatio > 1 {
		return fmt.Errorf("%s.softLimitRatio must be between 0 and 1", prefix)
	}
	if rule.HardLimitRatio < 0 || rule.HardLimitRatio > 1 {
		return fmt.Errorf("%s.hardLimitRatio must be between 0 and 1", prefix)
	}
	if rule.SoftLimitRatio > 0 && rule.HardLimitRatio > 0 && rule.SoftLimitRatio > rule.HardLimitRatio {
		return fmt.Errorf("%s.softLimitRatio must be less than or equal to hardLimitRatio", prefix)
	}
	if rule.MinRemainingCredit < 0 {
		return fmt.Errorf("%s.minRemainingCredit must not be negative", prefix)
	}
	if rule.ProjectionWindow < 0 {
		return fmt.Errorf("%s.projectionWindow must not be negative", prefix)
	}

	if strings.TrimSpace(rule.ProviderRef) != "" {
		if _, ok := tierCfg.Providers[rule.ProviderRef]; !ok {
			return fmt.Errorf("%s.providerRef %q does not match a configured provider", prefix, rule.ProviderRef)
		}
	}
	if strings.TrimSpace(rule.ProviderRef) == "" && strings.TrimSpace(rule.UsageQuery) == "" && strings.TrimSpace(rule.BurnRateQuery) == "" {
		return fmt.Errorf("%s must define providerRef, usageQuery, or burnRateQuery", prefix)
	}
	if (strings.TrimSpace(rule.UsageQuery) != "" || strings.TrimSpace(rule.BurnRateQuery) != "") && strings.TrimSpace(tierCfg.Prometheus.URL) == "" {
		return fmt.Errorf("%s uses prometheus queries but broker.tierRouting.prometheus.url is empty", prefix)
	}
	return nil
}

func hasTierRules(cfg model.BrokerConfig) bool {
	if len(cfg.Broker.TierRouting.ProviderRules) > 0 {
		return true
	}
	for _, pool := range cfg.Pools {
		if pool.HostedOverflow != nil && len(pool.HostedOverflow.BudgetRules) > 0 {
			return true
		}
		for _, backend := range pool.Backends {
			if len(backend.TierRules) > 0 {
				return true
			}
		}
	}
	return false
}

func backendNameConfigured(cfg model.BrokerConfig, name model.BackendName) bool {
	for _, pool := range cfg.Pools {
		if _, ok := pool.Backends[name]; ok {
			return true
		}
	}
	return false
}

func normalizeString(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func normalizeStringDefault(value, fallback string) string {
	normalized := normalizeString(value)
	if normalized == "" {
		return fallback
	}
	return normalized
}

func validateFairShare(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		fs := pool.FairShare
		if !fs.Enabled {
			continue
		}
		prefix := fmt.Sprintf("pools[%s].fairShare", pool.Name)
		if fs.UsageWindow < 0 {
			return fmt.Errorf("%s.usageWindow must not be negative", prefix)
		}
		if fs.StarvationAfter < 0 {
			return fmt.Errorf("%s.starvationAfter must not be negative", prefix)
		}
	}
	return nil
}

func validateReconcileRepositories(cfg model.GitHubWebhookConfig) error {
	for i, entry := range cfg.ReconcileRepositories {
		owner, repo, ok := strings.Cut(strings.TrimSpace(entry), "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(entry, "*") {
			return fmt.Errorf("broker.githubWebhook.reconcileRepositories[%d] %q must be owner/repo", i, entry)
		}
	}
	return nil
}

// validateWebhookLabels checks pools[].webhookLabels: labels must be non-empty,
// distinct pools must not share an identical label set, and the inbound
// GitHub webhook secret must be configured when any pool opts in.
func validateWebhookLabels(cfg model.BrokerConfig) error {
	seen := map[string]model.PoolName{}
	enabled := false
	for _, pool := range cfg.Pools {
		if err := validateWebhookWorkflowTrust(pool, cfg.GitHub.Scope); err != nil {
			return err
		}
		if pool.WebhookJobTimeout < 0 {
			return fmt.Errorf("pools[%s].webhookJobTimeout must not be negative", pool.Name)
		}
		for i, entry := range pool.WebhookRepositories {
			owner, repo, ok := strings.Cut(strings.TrimSpace(entry), "/")
			if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || (strings.Contains(repo, "*") && repo != "*") {
				return fmt.Errorf("pools[%s].webhookRepositories[%d] %q must be owner/repo or owner/*", pool.Name, i, entry)
			}
		}
		if len(pool.WebhookLabels) == 0 {
			if len(pool.WebhookRepositories) > 0 {
				return fmt.Errorf("pools[%s].webhookRepositories needs webhookLabels", pool.Name)
			}
			continue
		}
		enabled = true
		normalized := make([]string, 0, len(pool.WebhookLabels))
		for i, label := range pool.WebhookLabels {
			label = strings.ToLower(strings.TrimSpace(label))
			if label == "" {
				return fmt.Errorf("pools[%s].webhookLabels[%d] must not be empty", pool.Name, i)
			}
			if model.IsSizeLabel(label) {
				return fmt.Errorf("pools[%s].webhookLabels[%d] %q is reserved for runner size classes; configure broker.sizeClasses", pool.Name, i, label)
			}
			normalized = append(normalized, label)
		}
		sort.Strings(normalized)
		key := strings.Join(normalized, ",")
		if other, ok := seen[key]; ok {
			return fmt.Errorf("pools[%s].webhookLabels duplicates pools[%s].webhookLabels", pool.Name, other)
		}
		seen[key] = pool.Name
	}
	if !enabled {
		return nil
	}
	gh := cfg.Broker.GitHubWebhook
	if strings.TrimSpace(gh.Secret) == "" && strings.TrimSpace(gh.SecretRef) == "" {
		return fmt.Errorf("broker.githubWebhook requires secret or secretRef when pools[].webhookLabels is set")
	}
	return nil
}

var exactWorkflowPath = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_-][A-Za-z0-9_.-]*\.(yml|yaml)$`)
var exactWorkflowRepository = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func validateWebhookWorkflowTrust(pool model.PoolConfig, scope model.GitHubScope) error {
	trust := pool.WebhookWorkflowTrust
	if trust == nil {
		return nil
	}
	invalid := func(detail string) error {
		return fmt.Errorf("pools[%s].webhookWorkflowTrust %s", pool.Name, detail)
	}
	if len(pool.WebhookLabels) == 0 || len(trust.Rules) == 0 {
		return invalid("requires webhookLabels and at least one exact rule")
	}
	if pool.ScaleSet.Name != "" || pool.ScaleSet.ID != 0 || pool.HostedOverflow != nil {
		return invalid("cannot be combined with scale-set or hosted overflow routing")
	}
	for _, backend := range pool.Backends {
		if backend.WarmMin != 0 || backend.WarmMax != 0 || backend.WarmSchedule != nil {
			return invalid("requires cold-only backends")
		}
	}
	cloud := pool.Backends[model.BackendCloudRun]
	if cloud.Enabled && pool.EffectiveRoutingMode() != model.RoutingOverflow {
		return invalid("requires local-first overflow routing for Cloud Run")
	}
	if cloud.Enabled && cloud.Registration != model.RunnerRegistrationJIT {
		return invalid("requires JIT registration on Cloud Run")
	}
	allowed := map[string]bool{}
	for _, repo := range pool.WebhookRepositories {
		if cloud.Enabled {
			resolved, err := scope.ForRepository(repo)
			if err != nil || resolved.Type != model.GitHubScopeRepository || !strings.EqualFold(resolved.Owner+"/"+resolved.Repository, repo) {
				return invalid("requires Cloud Run registration on each requesting repository")
			}
		}
		if !exactWorkflowRepository.MatchString(repo) {
			return invalid("requires an exact webhookRepositories allowlist")
		}
		allowed[strings.ToLower(repo)] = true
	}
	seen := map[model.WebhookWorkflowRule]bool{}
	for _, rule := range trust.Rules {
		if !allowed[strings.ToLower(rule.Repository)] || !exactWorkflowPath.MatchString(rule.Path) ||
			rule.Job == "" || strings.TrimSpace(rule.Job) != rule.Job ||
			(rule.Event != "push" && rule.Event != "workflow_dispatch") {
			return invalid("rule requires an allowlisted repository, exact workflow path/job name, and push or workflow_dispatch event")
		}
		rule.Repository = strings.ToLower(rule.Repository)
		if seen[rule] {
			return invalid("has a duplicate rule")
		}
		seen[rule] = true
	}
	return nil
}

// validateSizeClasses checks broker.sizeClasses and keeps the size-* prefix
// out of pool identity labels. Size is a per-job request, not a pool.
func validateSizeClasses(cfg model.BrokerConfig) error {
	for _, pool := range cfg.Pools {
		for i, label := range pool.Labels {
			if model.IsSizeLabel(label) {
				return fmt.Errorf("pools[%s].labels[%d] %q is reserved for runner size classes; configure broker.sizeClasses", pool.Name, i, strings.TrimSpace(label))
			}
		}
	}
	if len(cfg.Broker.SizeClasses) == 0 {
		return nil
	}
	knownBackends := map[string]struct{}{}
	for _, pool := range cfg.Pools {
		for name := range pool.Backends {
			knownBackends[string(name)] = struct{}{}
		}
	}
	seen := map[string]string{}
	for rawName, class := range cfg.Broker.SizeClasses {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name != strings.TrimSpace(rawName) || !model.ValidSizeClassName(name) {
			return fmt.Errorf("broker.sizeClasses[%q]: name must be a lowercase DNS label such as small, default, or large", rawName)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("broker.sizeClasses[%q] duplicates %q", rawName, prev)
		}
		seen[name] = rawName
		if name != model.DefaultSizeClass && class.EmptyShape() {
			return fmt.Errorf("broker.sizeClasses[%s] must set runner or dind resources", name)
		}
		if err := validateContainerResources(fmt.Sprintf("broker.sizeClasses[%s].runner", name), class.Runner); err != nil {
			return err
		}
		if err := validateContainerResources(fmt.Sprintf("broker.sizeClasses[%s].dind", name), class.Dind); err != nil {
			return err
		}
		backendSeen := map[string]struct{}{}
		for i, backendName := range class.Backends {
			key := strings.TrimSpace(string(backendName))
			if key == "" {
				return fmt.Errorf("broker.sizeClasses[%s].backends[%d] must not be empty", name, i)
			}
			if key != string(backendName) {
				return fmt.Errorf("broker.sizeClasses[%s].backends[%d] %q must not have surrounding space", name, i, backendName)
			}
			if _, ok := backendSeen[key]; ok {
				return fmt.Errorf("broker.sizeClasses[%s].backends duplicates %q", name, key)
			}
			backendSeen[key] = struct{}{}
			if _, ok := knownBackends[key]; !ok {
				return fmt.Errorf("broker.sizeClasses[%s].backends: unknown backend %q", name, key)
			}
		}
	}
	return nil
}

func validateContainerResources(prefix string, resources model.ContainerResources) error {
	quantities := []struct {
		field string
		value string
	}{
		{prefix + ".requests.cpu", resources.Requests.CPU},
		{prefix + ".requests.memory", resources.Requests.Memory},
		{prefix + ".requests.ephemeral-storage", resources.Requests.EphemeralStorage},
		{prefix + ".limits.cpu", resources.Limits.CPU},
		{prefix + ".limits.memory", resources.Limits.Memory},
		{prefix + ".limits.ephemeral-storage", resources.Limits.EphemeralStorage},
	}
	for _, quantity := range quantities {
		if !model.ValidQuantity(quantity.value) {
			return fmt.Errorf("%s: invalid quantity %q", quantity.field, strings.TrimSpace(quantity.value))
		}
	}
	return nil
}

func validateScaleSetListener(cfg model.BrokerConfig) error {
	listener := cfg.Broker.ScaleSetListener
	switch listener.EffectiveMode() {
	case model.ScaleSetModeObserve, model.ScaleSetModeAllocate:
	default:
		return fmt.Errorf("broker.scaleSetListener.mode %q must be %q or %q", listener.Mode, model.ScaleSetModeObserve, model.ScaleSetModeAllocate)
	}
	names := map[string]model.PoolName{}
	ids := map[int]model.PoolName{}
	configured := 0
	for _, pool := range cfg.Pools {
		name := strings.TrimSpace(pool.ScaleSet.Name)
		id := pool.ScaleSet.ID
		if name == "" && id == 0 {
			continue
		}
		if name == "" || id <= 0 {
			return fmt.Errorf("pools[%s].scaleSet requires name and a positive id", pool.Name)
		}
		if other, ok := names[name]; ok {
			return fmt.Errorf("pools[%s].scaleSet.name %q duplicates pools[%s]", pool.Name, name, other)
		}
		if other, ok := ids[id]; ok {
			return fmt.Errorf("pools[%s].scaleSet.id %d duplicates pools[%s]", pool.Name, id, other)
		}
		names[name] = pool.Name
		ids[id] = pool.Name
		configured++
	}
	if !listener.Enabled {
		return nil
	}
	if configured == 0 {
		return fmt.Errorf("broker.scaleSetListener.enabled requires pools[].scaleSet.name and id")
	}
	if strings.TrimSpace(listener.SessionSecretRef) == "" {
		return fmt.Errorf("broker.scaleSetListener.sessionSecretRef is required when the listener is enabled")
	}
	return nil
}

func validateManagedAzureVM(cfg model.BrokerConfig) error {
	var managed *model.AzureVMBackendConfig
	for _, pool := range cfg.Pools {
		for name, target := range pool.Backends {
			if target.AzureVM == nil {
				continue
			}
			if name != model.BackendAzureVM {
				return fmt.Errorf("azureVM configuration requires the azure-vm backend")
			}
			if HAEnabled(cfg.Broker) {
				return fmt.Errorf("managed azure-vm requires a single broker without HA until distributed physical-runner claims are supported")
			}
			if cfg.GitHub.Auth.SecretRef == "" {
				return fmt.Errorf("managed azure-vm requires github.auth.secretRef")
			}
			c := target.AzureVM
			owner, repo, ok := strings.Cut(c.Repository, "/")
			if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || len(c.RunnerNames) == 0 {
				return fmt.Errorf("managed azure-vm requires a repository and runnerNames")
			}
			scope, err := cfg.GitHub.Scope.ForRepository(c.Repository)
			if err != nil {
				return err
			}
			if scope.Type != model.GitHubScopeRepository || !strings.EqualFold(scope.Owner+"/"+scope.Repository, c.Repository) {
				return fmt.Errorf("managed azure-vm repository must match the broker repository scope")
			}
			seen := map[string]bool{}
			for _, name := range c.RunnerNames {
				key := strings.ToLower(strings.TrimSpace(name))
				if key == "" || seen[key] {
					return fmt.Errorf("managed azure-vm runnerNames must be nonempty and unique")
				}
				seen[key] = true
			}
			if target.WarmMin != 0 || target.WarmMax != 0 {
				return fmt.Errorf("pools[%s].backends[%s]: warm runners are not supported for managed azure-vm; named physical machines are leased, not launched, and a warm reservation would double-count them", pool.Name, name)
			}
			if target.MaxRunners > len(c.RunnerNames) || target.CrossPoolMaxRunners != len(c.RunnerNames) {
				return fmt.Errorf("pools[%s].backends[%s]: managed azure-vm requires shared capacity equal to its named physical runners", pool.Name, name)
			}
			if managed != nil && !reflect.DeepEqual(managed, c) {
				return fmt.Errorf("managed azure-vm target must be identical across pools")
			}
			managed = c
		}
	}
	if managed != nil {
		for _, pool := range cfg.Pools {
			if target, ok := pool.Backends[model.BackendAzureVM]; ok && target.AzureVM == nil {
				return fmt.Errorf("managed azure-vm cannot mix with legacy static-label pools")
			}
		}
	}
	return nil
}

func validateOIDCIssuers(issuers []model.OIDCIssuerConfig) error {
	if len(issuers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(issuers))
	for i, entry := range issuers {
		issuer := strings.TrimSpace(entry.Issuer)
		if issuer == "" {
			return fmt.Errorf("broker.api.oidcIssuers[%d].issuer must be non-empty", i)
		}
		if err := validateHTTPURL(issuer); err != nil {
			return fmt.Errorf("broker.api.oidcIssuers[%d].issuer: %w", i, err)
		}
		if _, dup := seen[issuer]; dup {
			return fmt.Errorf("broker.api.oidcIssuers[%d].issuer: duplicate issuer %q", i, issuer)
		}
		seen[issuer] = struct{}{}

		if len(entry.AllowedAlgorithms) == 0 {
			return fmt.Errorf("broker.api.oidcIssuers[%d].allowedAlgorithms must be non-empty", i)
		}
		for _, alg := range entry.AllowedAlgorithms {
			switch alg {
			case "RS256", "PS256", "PS384", "PS512":
			default:
				return fmt.Errorf("broker.api.oidcIssuers[%d].allowedAlgorithms: unsupported algorithm %q (supported: RS256, PS256, PS384, PS512)", i, alg)
			}
		}
		if jwksURI := strings.TrimSpace(entry.JWKSURI); jwksURI != "" {
			if err := validateHTTPURL(jwksURI); err != nil {
				return fmt.Errorf("broker.api.oidcIssuers[%d].jwksURI: %w", i, err)
			}
		}
	}
	return nil
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return fmt.Errorf("URL %q must use http or https with a non-empty host", raw)
	}
	return nil
}
