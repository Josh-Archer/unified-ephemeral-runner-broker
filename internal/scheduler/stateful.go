package scheduler

import (
	"sync"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
)

type orderedScheduler struct {
	mu      sync.Mutex
	cursors map[model.PoolName]int
	active  map[model.PoolName]map[model.BackendName]int
	order   func(model.PoolConfig) []model.BackendName
}

func newOrderedScheduler(order func(model.PoolConfig) []model.BackendName) *orderedScheduler {
	return &orderedScheduler{
		cursors: map[model.PoolName]int{},
		active:  map[model.PoolName]map[model.BackendName]int{},
		order: func(pool model.PoolConfig) []model.BackendName {
			return routingBackends(pool, order)
		},
	}
}

func routingBackends(pool model.PoolConfig, legacyOrder func(model.PoolConfig) []model.BackendName) []model.BackendName {
	switch pool.EffectiveRoutingMode() {
	case model.RoutingRoundRobin:
		return orderedBackends(pool)
	case model.RoutingPercentage:
		return weightedBackends(pool)
	default:
		return legacyOrder(pool)
	}
}

func (s *orderedScheduler) Reserve(pool model.PoolConfig, request model.AllocationRequest) (model.BackendName, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.active[pool.Name]; !ok {
		s.active[pool.Name] = map[model.BackendName]int{}
	}

	pinned := request.Backend
	if pinned != nil {
		cfg, ok := pool.Backends[*pinned]
		if !ok {
			return "", ErrUnknownBackend
		}
		if !backendAvailable(cfg, s.active[pool.Name][*pinned], s.activeBackendLocked(*pinned)) {
			return "", ErrNoCapacity
		}
		s.active[pool.Name][*pinned]++
		return *pinned, nil
	}

	backends := s.order(pool)
	if len(backends) == 0 {
		return "", ErrNoCapacity
	}

	start := s.cursors[pool.Name] % len(backends)
	for offset := range len(backends) {
		candidate := backends[(start+offset)%len(backends)]
		cfg := pool.Backends[candidate]
		if !backendAvailable(cfg, s.active[pool.Name][candidate], s.activeBackendLocked(candidate)) {
			continue
		}
		s.active[pool.Name][candidate]++
		s.cursors[pool.Name] = (start + offset + 1) % len(backends)
		return candidate, nil
	}

	return "", ErrNoCapacity
}

func (s *orderedScheduler) Release(pool model.PoolName, backend model.BackendName, allocation model.AllocationStatus) {
	_ = allocation
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.active[pool]; !ok {
		return
	}
	if s.active[pool][backend] > 0 {
		s.active[pool][backend]--
	}
}

func (s *orderedScheduler) Active(pool model.PoolName, backend model.BackendName) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[pool][backend]
}

func (s *orderedScheduler) activeBackendLocked(backend model.BackendName) int {
	total := 0
	for _, poolAct := range s.active {
		total += poolAct[backend]
	}
	return total
}

func backendAvailable(cfg model.BackendConfig, active int, activeBackend int) bool {
	if !cfg.Enabled || !cfg.Healthy {
		return false
	}
	if active >= cfg.MaxRunners {
		return false
	}
	if cfg.CrossPoolMaxRunners > 0 && activeBackend >= cfg.CrossPoolMaxRunners {
		return false
	}
	return true
}

// backendWeight returns the number of ring slots for a backend. Config
// validation bounds weights wherever they are used; the clamp keeps a config
// that skipped validation from building an unbounded ring on every Reserve.
func backendWeight(cfg model.BackendConfig) int {
	switch {
	case cfg.Weight > model.MaxPercentageWeight:
		return model.MaxPercentageWeight
	case cfg.Weight > 0:
		return cfg.Weight
	default:
		return 1
	}
}
