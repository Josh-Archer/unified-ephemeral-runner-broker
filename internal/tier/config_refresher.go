package tier

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier/promclient"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/tier/provider"
)

type SecretReader interface {
	ReadSecret(context.Context, string) (map[string]string, error)
}

type ConfigRefresher struct {
	cfg          model.BrokerConfig
	secretReader SecretReader
	providers    provider.Client
	now          func() time.Time
	runnerLimits map[model.BackendName]int
}

func NewConfigRefresher(cfg model.BrokerConfig, secretReader SecretReader) *ConfigRefresher {
	return &ConfigRefresher{
		cfg:          cfg,
		secretReader: secretReader,
		providers:    provider.NewHTTPClient(resolvePrometheusTimeout(cfg.Broker.TierRouting.Prometheus.Timeout)),
		now:          time.Now,
		runnerLimits: make(map[model.BackendName]int),
	}
}

func (r *ConfigRefresher) Refresh(ctx context.Context) ([]Decision, error) {
	if r == nil || !r.cfg.Broker.TierRouting.Enabled {
		return nil, nil
	}
	now := r.now()
	decisions := map[decisionKey]Decision{}
	var firstErr error
	for index, ruleCfg := range r.cfg.Broker.TierRouting.ProviderRules {
		if strings.TrimSpace(ruleCfg.Name) == "" {
			ruleCfg.Name = fmt.Sprintf("unnamed-provider-%d", index)
		}
		decision, err := r.refreshProviderRule(ctx, ruleCfg, now)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		r.addProviderRuleDecisions(decisions, decision, ruleCfg)
	}
	for name, config := range r.cfg.Broker.TierRouting.RunnerLimits {
		decision, err := r.refreshRunnerLimit(ctx, name, config, now)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		mergeDecision(decisions, decision)
	}
	for _, pool := range r.cfg.Pools {
		for backendName, backendCfg := range pool.Backends {
			for index, ruleCfg := range backendCfg.TierRules {
				if strings.TrimSpace(ruleCfg.Name) == "" {
					ruleCfg.Name = fmt.Sprintf("unnamed-backend-%d", index)
				}
				decision, err := r.refreshRule(ctx, pool.Name, backendName, ruleCfg, now)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				mergeDecision(decisions, decision)
			}
		}
		if pool.HostedOverflow != nil && pool.HostedOverflow.Enabled {
			for index, ruleCfg := range pool.HostedOverflow.BudgetRules {
				if strings.TrimSpace(ruleCfg.Name) == "" {
					ruleCfg.Name = fmt.Sprintf("unnamed-overflow-%d", index)
				}
				decision, err := r.refreshRule(ctx, pool.Name, model.HostedOverflowBudgetBackend, ruleCfg, now)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				mergeDecision(decisions, decision)
			}
		}
	}
	return sortedDecisions(decisions), firstErr
}

// Refresh is called on startup and then by the serial refresh loop. Keep the
// previous step across samples and failed queries so a transient fluctuation
// cannot reopen a slot.
func (r *ConfigRefresher) refreshRunnerLimit(ctx context.Context, name model.BackendName, cfg model.TierRunnerLimitConfig, now time.Time) (Decision, error) {
	usage, err := r.prometheusValue(ctx, cfg.UsageQuery)
	if err != nil {
		return Decision{}, fmt.Errorf("runner limit for %s: %w", name, err)
	}
	if !(0 <= usage && usage <= 1) {
		return Decision{}, fmt.Errorf("runner limit for %s: usage %v is outside [0, 1]", name, usage)
	}

	previous := r.runnerLimits[name]
	decision := Decision{Backend: name, State: StateHealthy, Action: ActionObserveOnly, UpdatedAt: now}
	for _, step := range cfg.Steps {
		if usage >= step.At || (previous > 0 && previous <= step.MaxRunners && usage >= step.RecoverBelow) {
			decision.RunnerLimit = step.MaxRunners
			decision.State = StateApproaching
		}
	}
	r.runnerLimits[name] = decision.RunnerLimit
	return decision, nil
}

func (r *ConfigRefresher) refreshRule(ctx context.Context, pool model.PoolName, backendName model.BackendName, ruleCfg model.TierRuleConfig, now time.Time) (Decision, error) {
	rule := Rule{
		Name:               ruleCfg.Name,
		Action:             normalizeAction(ruleCfg.Action),
		SoftLimitRatio:     ruleCfg.SoftLimitRatio,
		HardLimitRatio:     ruleCfg.HardLimitRatio,
		MinRemainingCredit: ruleCfg.MinRemainingCredit,
		ProjectionWindow:   ruleCfg.ProjectionWindow,
		Combine:            CombineMostRestrictive,
	}
	snapshots := make([]SourceSnapshot, 0, 2)
	var providerSnapshot SourceSnapshot
	var firstErr error
	var usageValue float64
	var hasUsage bool
	var usageNoData bool
	if strings.TrimSpace(ruleCfg.ProviderRef) != "" {
		var err error
		providerSnapshot, err = r.providerSnapshot(ctx, ruleCfg.ProviderRef, now)
		if err != nil {
			firstErr = err
			snapshots = append(snapshots, SourceSnapshot{
				Source:    ruleCfg.ProviderRef,
				UpdatedAt: now,
				Err:       err.Error(),
			})
		} else {
			snapshots = append(snapshots, providerSnapshot)
		}
	}

	if strings.TrimSpace(ruleCfg.UsageQuery) != "" {
		value, measured, queryErr := r.prometheusReading(ctx, ruleCfg.UsageQuery)
		usageValue, hasUsage = value, measured
		usageNoData = queryErr == nil && !measured
		if queryErr != nil {
			if firstErr == nil {
				firstErr = queryErr
			}
			snapshots = append(snapshots, SourceSnapshot{
				Source:    "prometheus",
				UpdatedAt: now,
				Err:       queryErr.Error(),
			})
		} else if providerSnapshot.Limit > 0 || providerSnapshot.RemainingCredit > 0 {
			providerSnapshot.Used = value
			providerSnapshot.UpdatedAt = now
			snapshots = replaceProviderSnapshot(snapshots, providerSnapshot)
		} else {
			snapshots = append(snapshots, SourceSnapshot{
				Source:    "prometheus",
				Limit:     1,
				Used:      value,
				UpdatedAt: now,
			})
		}
	}

	if strings.TrimSpace(ruleCfg.BurnRateQuery) != "" {
		value, queryErr := r.prometheusValue(ctx, ruleCfg.BurnRateQuery)
		if queryErr != nil {
			if firstErr == nil {
				firstErr = queryErr
			}
			snapshots = append(snapshots, SourceSnapshot{
				Source:    "prometheus-burn-rate",
				UpdatedAt: now,
				Err:       queryErr.Error(),
			})
		} else if providerSnapshot.Limit > 0 || providerSnapshot.RemainingCredit > 0 {
			providerSnapshot.BurnRate = value
			providerSnapshot.UpdatedAt = now
			snapshots = replaceProviderSnapshot(snapshots, providerSnapshot)
		} else {
			snapshots = append(snapshots, SourceSnapshot{
				Source:    "prometheus-burn-rate",
				Limit:     1,
				BurnRate:  value,
				UpdatedAt: now,
			})
		}
	}

	decision := Evaluate(EvaluationInput{
		Pool:      pool,
		Backend:   backendName,
		Rule:      rule,
		Snapshots: snapshots,
		Now:       now,
	})
	if strings.TrimSpace(ruleCfg.UsageQuery) != "" {
		threshold := ruleCfg.HardLimitRatio
		if decision.State == StateApproaching && ruleCfg.SoftLimitRatio > 0 {
			threshold = ruleCfg.SoftLimitRatio
		}
		if providerSnapshot.Limit > 0 {
			threshold *= providerSnapshot.Limit
		}
		name := ruleCfg.Name
		if name == "" {
			name = "unnamed"
		}
		reading := RuleReading{Name: name, Source: "prometheus", Value: usageValue, HasValue: hasUsage && firstErr == nil && !math.IsNaN(usageValue) && !math.IsInf(usageValue, 0), NoData: usageNoData, Threshold: threshold, Combined: ruleCfg.MinRemainingCredit > 0 || strings.TrimSpace(ruleCfg.BurnRateQuery) != "", State: decision.State, Action: decision.Action, Since: now}
		decision.Rules = []RuleReading{reading}
		decision.WinningRule = name
	}
	return decision, firstErr
}

func (r *ConfigRefresher) refreshProviderRule(ctx context.Context, ruleCfg model.ProviderTierRuleConfig, now time.Time) (Decision, error) {
	return r.refreshRule(ctx, "", "", model.TierRuleConfig{
		Name:               ruleCfg.Name,
		ProviderRef:        ruleCfg.ProviderRef,
		UsageQuery:         ruleCfg.UsageQuery,
		BurnRateQuery:      ruleCfg.BurnRateQuery,
		SoftLimitRatio:     ruleCfg.SoftLimitRatio,
		HardLimitRatio:     ruleCfg.HardLimitRatio,
		MinRemainingCredit: ruleCfg.MinRemainingCredit,
		ProjectionWindow:   ruleCfg.ProjectionWindow,
		Action:             ruleCfg.Action,
	}, now)
}

func (r *ConfigRefresher) addProviderRuleDecisions(decisions map[decisionKey]Decision, decision Decision, ruleCfg model.ProviderTierRuleConfig) {
	providerCfg, ok := r.cfg.Broker.TierRouting.Providers[ruleCfg.ProviderRef]
	if !ok {
		return
	}
	for _, pool := range r.cfg.Pools {
		for backendName, backendCfg := range pool.Backends {
			if !providerRuleMatchesBackend(ruleCfg, providerCfg, backendName, backendCfg) {
				continue
			}
			next := decision
			next.Pool = pool.Name
			next.Backend = backendName
			mergeDecision(decisions, next)
		}
	}
}

func (r *ConfigRefresher) providerSnapshot(ctx context.Context, ref string, now time.Time) (SourceSnapshot, error) {
	providerCfg, ok := r.cfg.Broker.TierRouting.Providers[ref]
	if !ok {
		return SourceSnapshot{}, fmt.Errorf("provider ref %q is not configured", ref)
	}
	secret, err := r.readSecret(ctx, providerCfg.SecretRef)
	if err != nil {
		return SourceSnapshot{}, err
	}
	snapshotURL := strings.TrimSpace(secret["snapshot_url"])
	if snapshotURL == "" {
		snapshotURL = strings.TrimSpace(secret["url"])
	}
	if snapshotURL == "" {
		return SourceSnapshot{}, fmt.Errorf("provider %q secret is missing snapshot_url", ref)
	}
	token := strings.TrimSpace(secret["token"])
	if token == "" {
		token = strings.TrimSpace(secret["bearer_token"])
	}
	snapshot, err := r.providers.Snapshot(ctx, provider.Request{
		Provider: providerCfg.Provider,
		Mode:     providerCfg.Mode,
		URL:      snapshotURL,
		Token:    token,
		Source:   ref,
	})
	if err != nil {
		return SourceSnapshot{}, err
	}
	if snapshot.UpdatedAt.IsZero() {
		snapshot.UpdatedAt = now
	}
	return SourceSnapshot{
		Source:          snapshot.Source,
		Limit:           snapshot.Limit,
		Used:            snapshot.Used,
		BurnRate:        snapshot.BurnRate,
		RemainingCredit: snapshot.RemainingCredit,
		WindowEnd:       snapshot.WindowEnd,
		UpdatedAt:       snapshot.UpdatedAt,
		Err:             snapshot.Err,
	}, nil
}

// CheckFreshPressure is independent of cached tier state and its fallback.
func (r *ConfigRefresher) CheckFreshPressure(ctx context.Context, query string) bool {
	client, err := r.prometheusClient(ctx)
	if err != nil {
		return false
	}
	value, err := client.QueryInstantScalar(ctx, query)
	return err == nil && value == 1
}

func (r *ConfigRefresher) prometheusValue(ctx context.Context, query string) (float64, error) {
	value, _, err := r.prometheusReading(ctx, query)
	return value, err
}

func (r *ConfigRefresher) prometheusReading(ctx context.Context, query string) (float64, bool, error) {
	client, err := r.prometheusClient(ctx)
	if err != nil {
		return 0, false, err
	}
	return client.QueryInstantReading(ctx, query)
}

func (r *ConfigRefresher) prometheusClient(ctx context.Context) (promclient.Client, error) {
	promCfg := r.cfg.Broker.TierRouting.Prometheus
	token := ""
	if strings.TrimSpace(promCfg.SecretRef) != "" {
		secret, err := r.readSecret(ctx, promCfg.SecretRef)
		if err != nil {
			return promclient.Client{}, err
		}
		token = strings.TrimSpace(secret["bearer_token"])
		if token == "" {
			token = strings.TrimSpace(secret["token"])
		}
	}
	return promclient.Client{
		BaseURL:     promCfg.URL,
		BearerToken: token,
		Timeout:     resolvePrometheusTimeout(promCfg.Timeout),
	}, nil
}

func (r *ConfigRefresher) readSecret(ctx context.Context, ref string) (map[string]string, error) {
	if strings.TrimSpace(ref) == "" {
		return map[string]string{}, nil
	}
	if r.secretReader == nil {
		return nil, fmt.Errorf("secret reader is not configured")
	}
	return r.secretReader.ReadSecret(ctx, ref)
}

func replaceProviderSnapshot(snapshots []SourceSnapshot, providerSnapshot SourceSnapshot) []SourceSnapshot {
	for index, snapshot := range snapshots {
		if snapshot.Source == providerSnapshot.Source {
			snapshots[index] = providerSnapshot
			return snapshots
		}
	}
	return append(snapshots, providerSnapshot)
}

func normalizeAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case ActionObserveOnly:
		return ActionObserveOnly
	case ActionDeprioritize:
		return ActionDeprioritize
	default:
		return ActionDisable
	}
}

func resolvePrometheusTimeout(timeout time.Duration) time.Duration {
	if timeout > 0 {
		return timeout
	}
	return 2 * time.Second
}

type decisionKey struct {
	pool    model.PoolName
	backend model.BackendName
}

func mergeDecision(decisions map[decisionKey]Decision, next Decision) {
	key := decisionKey{pool: next.Pool, backend: next.Backend}
	current, ok := decisions[key]
	if !ok {
		decisions[key] = next
		return
	}
	rules := append(append([]RuleReading(nil), current.Rules...), next.Rules...)
	if decisionMoreRestrictive(next, current) {
		next.WinningRuleIndex += len(current.Rules)
		current = next
	}
	current.Rules = rules
	decisions[key] = current
}

func sortedDecisions(decisions map[decisionKey]Decision) []Decision {
	result := make([]Decision, 0, len(decisions))
	for _, decision := range decisions {
		result = append(result, decision)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Pool != result[j].Pool {
			return result[i].Pool < result[j].Pool
		}
		return result[i].Backend < result[j].Backend
	})
	return result
}

func decisionMoreRestrictive(candidate, current Decision) bool {
	if decisionStateRank(candidate) != decisionStateRank(current) {
		return decisionStateRank(candidate) > decisionStateRank(current)
	}
	return decisionActionRank(candidate.Action) > decisionActionRank(current.Action)
}

func decisionStateRank(decision Decision) int {
	if decision.Stale {
		return 2
	}
	switch decision.State {
	case StateExceeded:
		return 4
	case StateApproaching:
		return 3
	case StateUnknown:
		return 2
	default:
		return 1
	}
}

func decisionActionRank(action string) int {
	switch normalizeAction(action) {
	case ActionDisable:
		return 3
	case ActionDeprioritize:
		return 2
	default:
		return 1
	}
}

func providerRuleMatchesBackend(ruleCfg model.ProviderTierRuleConfig, providerCfg model.TierProviderConfig, backendName model.BackendName, backendCfg model.BackendConfig) bool {
	if len(ruleCfg.Backends) > 0 {
		for _, candidate := range ruleCfg.Backends {
			if candidate == backendName {
				return true
			}
		}
		return false
	}
	return backendProvider(backendName, backendCfg) == strings.ToLower(strings.TrimSpace(providerCfg.Provider))
}

func backendProvider(backendName model.BackendName, backendCfg model.BackendConfig) string {
	for _, capability := range backendCfg.Capabilities {
		switch strings.ToLower(strings.TrimSpace(capability)) {
		case "cloud:aws":
			return "aws"
		case "cloud:azure":
			return "azure"
		case "cloud:gcp":
			return "gcp"
		}
	}
	switch backendName {
	case model.BackendCodeBuild, model.BackendLambda, model.BackendEC2:
		return "aws"
	case model.BackendCloudRun, model.BackendGCE:
		return "gcp"
	case model.BackendAzureFunctions, model.BackendAzureContainerAppsJobs, model.BackendAzureVM:
		return "azure"
	default:
		return ""
	}
}
