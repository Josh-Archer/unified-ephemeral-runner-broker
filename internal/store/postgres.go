package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Postgres is a multi-replica shared state store backed by PostgreSQL.
type Postgres struct {
	db *sql.DB
}

// NewPostgres opens a PostgreSQL store and ensures schema exists.
func NewPostgres(cfg model.StateStoreConfig) (*Postgres, error) {
	dsn, err := resolvePostgresDSN(cfg)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres state store: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres state store: %w", err)
	}

	store := &Postgres{db: db}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func resolvePostgresDSN(cfg model.StateStoreConfig) (string, error) {
	if dsn := strings.TrimSpace(cfg.DSN); dsn != "" {
		return dsn, nil
	}
	envName := strings.TrimSpace(cfg.DSNEnv)
	if envName == "" {
		envName = "UECB_STATE_STORE_DSN"
	}
	if dsn := strings.TrimSpace(os.Getenv(envName)); dsn != "" {
		return dsn, nil
	}
	return "", fmt.Errorf("broker.stateStore.dsn or env %s is required when type is postgres", envName)
}

func (p *Postgres) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS uecb_allocations (
  id TEXT PRIMARY KEY,
  workflow_job_id BIGINT,
  pool TEXT NOT NULL,
  backend TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  tenant TEXT NOT NULL DEFAULT 'default',
  payload JSONB NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS uecb_hosted_holds (
  key TEXT PRIMARY KEY,
  repository TEXT NOT NULL,
  job_id BIGINT NOT NULL,
  pool TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL
);
ALTER TABLE uecb_allocations ADD COLUMN IF NOT EXISTS workflow_job_id BIGINT;
CREATE UNIQUE INDEX IF NOT EXISTS uecb_allocations_workflow_job_id_idx
  ON uecb_allocations (workflow_job_id) WHERE workflow_job_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS uecb_allocations_active_idx
  ON uecb_allocations (pool, backend, state);
CREATE INDEX IF NOT EXISTS uecb_allocations_backend_active_idx
  ON uecb_allocations (backend, state);
CREATE INDEX IF NOT EXISTS uecb_allocations_tenant_idx
  ON uecb_allocations (pool, tenant, state);

CREATE TABLE IF NOT EXISTS uecb_leader_leases (
  name TEXT PRIMARY KEY,
  holder TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS uecb_admission_state (
  id SMALLINT PRIMARY KEY CHECK (id = 1),
  payload JSONB NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS uecb_webhook_inbox (
  id BIGSERIAL PRIMARY KEY,
  delivery_id TEXT NOT NULL UNIQUE,
  payload JSONB NOT NULL,
  attempts INT NOT NULL DEFAULT 0,
  locked_until TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
  received_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`
	if _, err := p.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate postgres state store: %w", err)
	}
	return nil
}

func (p *Postgres) Save(status model.AllocationStatus) error {
	status = stampFinished(status, time.Now())
	payload, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("encode allocation: %w", err)
	}
	tenant := normalizeTenant(status.Tenant)
	workflowJobID := allocationWorkflowJobID(status)
	_, err = p.db.Exec(`
INSERT INTO uecb_allocations (id, workflow_job_id, pool, backend, state, tenant, payload, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
ON CONFLICT (id) DO UPDATE SET
  workflow_job_id = EXCLUDED.workflow_job_id,
  pool = EXCLUDED.pool,
  backend = EXCLUDED.backend,
  state = EXCLUDED.state,
  tenant = EXCLUDED.tenant,
  payload = EXCLUDED.payload,
  updated_at = NOW()
`, status.ID, workflowJobID, string(status.Pool), string(status.SelectedBackend), string(status.State), tenant, payload)
	if err != nil {
		return fmt.Errorf("save allocation: %w", err)
	}
	return nil
}

func (p *Postgres) Delete(id string) error {
	_, err := p.db.Exec(`DELETE FROM uecb_allocations WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete allocation: %w", err)
	}
	return nil
}

func (p *Postgres) Get(id string) (model.AllocationStatus, bool) {
	var payload []byte
	err := p.db.QueryRow(`SELECT payload FROM uecb_allocations WHERE id = $1`, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return model.AllocationStatus{}, false
	}
	if err != nil {
		return model.AllocationStatus{}, false
	}
	var status model.AllocationStatus
	if err := json.Unmarshal(payload, &status); err != nil {
		return model.AllocationStatus{}, false
	}
	return status, true
}

func (p *Postgres) List() []model.AllocationStatus {
	rows, err := p.db.Query(`SELECT payload FROM uecb_allocations`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	result := make([]model.AllocationStatus, 0)
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			continue
		}
		var status model.AllocationStatus
		if err := json.Unmarshal(payload, &status); err != nil {
			continue
		}
		result = append(result, status)
	}
	return result
}

func (p *Postgres) MarkState(id string, state model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := p.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		*current = applyMarkState(*current, state, now, message)
		return true
	})
	return status, saved
}

func (p *Postgres) CompareAndMarkState(id string, expectedFrom model.AllocationState, to model.AllocationState, now time.Time, message string) (model.AllocationStatus, bool) {
	status, saved, _ := p.UpdateAllocation(id, func(current *model.AllocationStatus) bool {
		if current.State != expectedFrom {
			return false
		}
		*current = applyMarkState(*current, to, now, message)
		return true
	})
	if !saved {
		return model.AllocationStatus{}, false
	}
	return status, true
}

func (p *Postgres) SaveIfState(status model.AllocationStatus, expectedFrom model.AllocationState) (bool, error) {
	_, saved, err := p.UpdateAllocation(status.ID, func(current *model.AllocationStatus) bool {
		if current.State != expectedFrom {
			return false
		}
		*current = status
		return true
	})
	return saved, err
}

func (p *Postgres) UpdateAllocation(id string, update func(*model.AllocationStatus) bool) (model.AllocationStatus, bool, error) {

	tx, err := p.db.Begin()
	if err != nil {
		return model.AllocationStatus{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	current, ok, err := p.getForUpdate(tx, id)
	if err != nil || !ok {
		return model.AllocationStatus{}, false, err
	}
	status := current
	if !update(&status) {
		return current, false, nil
	}
	if err := p.saveTx(tx, status); err != nil {
		return model.AllocationStatus{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.AllocationStatus{}, false, err
	}
	return status, true, nil
}

func (p *Postgres) SaveIfCapacity(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int) error {
	return p.SaveIfCapacityGroup(status, maxRunners, tenantQuota, backendLimit, nil, 0)
}

func (p *Postgres) SaveIfCapacityGroup(status model.AllocationStatus, maxRunners int, tenantQuota int, backendLimit int, groupMembers []model.BackendName, groupCap int) error {
	return p.SaveWithCapacityLimits(status, CapacityLimits{
		PoolBackend: maxRunners, Tenant: tenantQuota, Backend: backendLimit, Group: groupCap, GroupMembers: groupMembers,
	})
}

func (p *Postgres) SaveWithCapacityLimits(status model.AllocationStatus, limits CapacityLimits) error {
	tx, err := p.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if limits.Fleet > 0 {
		// Serialize capped admissions across replicas. At READ COMMITTED the
		// count observes the preceding reservation after this lock is acquired.
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(1976566594, 1)"); err != nil {
			return fmt.Errorf("lock fleet capacity: %w", err)
		}
		var active int
		if err := tx.QueryRow(fleetActiveSQL, status.ID).Scan(&active); err != nil {
			return fmt.Errorf("count fleet allocations: %w", err)
		}
		if active >= limits.Fleet {
			return ErrNoCapacity
		}
	}

	if limits.PoolBackend > 0 {
		var active int
		err = tx.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE pool = $1 AND backend = $2 AND state IN ('reserved', 'ready', 'warm') AND id <> $3
`, string(status.Pool), string(status.SelectedBackend), status.ID).Scan(&active)
		if err != nil {
			return fmt.Errorf("count active allocations: %w", err)
		}
		if active >= limits.PoolBackend {
			return ErrNoCapacity
		}
	}
	if limits.Backend > 0 {
		var backendActive int
		err = tx.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE backend = $1 AND state IN ('reserved', 'ready', 'warm') AND id <> $2
`, string(status.SelectedBackend), status.ID).Scan(&backendActive)
		if err != nil {
			return fmt.Errorf("count backend allocations: %w", err)
		}
		if backendActive >= limits.Backend {
			return ErrNoCapacity
		}
	}
	if limits.Tenant > 0 {
		var tenantActive int
		err = tx.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE pool = $1 AND tenant = $2 AND state IN ('reserved', 'ready', 'warm') AND id <> $3
`, string(status.Pool), normalizeTenant(status.Tenant), status.ID).Scan(&tenantActive)
		if err != nil {
			return fmt.Errorf("count tenant allocations: %w", err)
		}
		if tenantActive >= limits.Tenant {
			return ErrNoCapacity
		}
	}
	if limits.Group > 0 {
		members := limits.GroupMembers
		if len(members) == 0 {
			members = []model.BackendName{status.SelectedBackend}
		}
		args := make([]any, 0, len(members)+1)
		placeholders := make([]string, 0, len(members))
		for i, member := range members {
			placeholders = append(placeholders, fmt.Sprintf("$%d", i+1))
			args = append(args, string(member))
		}
		args = append(args, status.ID)
		var groupActive int
		err = tx.QueryRow(fmt.Sprintf(`
SELECT COUNT(*) FROM uecb_allocations
WHERE backend IN (%s) AND state IN ('reserved', 'ready', 'warm') AND id <> $%d
`, strings.Join(placeholders, ","), len(args)), args...).Scan(&groupActive)
		if err != nil {
			return fmt.Errorf("count capacity group allocations: %w", err)
		}
		if groupActive >= limits.Group {
			return ErrNoCapacity
		}
	}
	if err := p.saveTx(tx, status); err != nil {
		return err
	}
	return tx.Commit()
}

const fleetActiveSQL = `
SELECT
  (SELECT COUNT(*) FROM uecb_allocations
   WHERE state IN ('reserved', 'ready', 'warm') AND id <> $1)
  + (SELECT COUNT(*) FROM uecb_hosted_holds WHERE expires_at > NOW())
`

func (p *Postgres) CountFleetActive() (int, error) {
	var active int
	err := p.db.QueryRow(fleetActiveSQL, "").Scan(&active)
	return active, err
}

// HoldHostedJob serializes with fleet admissions so a reservation never
// counts around a hold that is being recorded.
func (p *Postgres) HoldHostedJob(hold HostedHold) (bool, error) {
	if hold.Key == "" {
		hold.Key = HostedHoldKey(hold.Repository, hold.JobID)
	}
	tx, err := p.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(1976566594, 1)"); err != nil {
		return false, fmt.Errorf("lock fleet capacity: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM uecb_hosted_holds WHERE expires_at <= NOW()"); err != nil {
		return false, fmt.Errorf("prune hosted holds: %w", err)
	}
	res, err := tx.Exec(`
INSERT INTO uecb_hosted_holds (key, repository, job_id, pool, created_at, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (key) DO NOTHING
`, hold.Key, hold.Repository, hold.JobID, string(hold.Pool), hold.CreatedAt, hold.ExpiresAt)
	if err != nil {
		return false, fmt.Errorf("save hosted hold: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (p *Postgres) ReleaseHostedJob(repository string, jobID int64) (bool, error) {
	res, err := p.db.Exec(`DELETE FROM uecb_hosted_holds WHERE key = $1`, HostedHoldKey(repository, jobID))
	if err != nil {
		return false, fmt.Errorf("release hosted hold: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (p *Postgres) ListHostedHolds() ([]HostedHold, error) {
	rows, err := p.db.Query(`
SELECT key, repository, job_id, pool, created_at, expires_at FROM uecb_hosted_holds
WHERE expires_at > NOW()
ORDER BY created_at, key
`)
	if err != nil {
		return nil, fmt.Errorf("list hosted holds: %w", err)
	}
	defer rows.Close()
	var out []HostedHold
	for rows.Next() {
		var hold HostedHold
		var pool string
		if err := rows.Scan(&hold.Key, &hold.Repository, &hold.JobID, &pool, &hold.CreatedAt, &hold.ExpiresAt); err != nil {
			return nil, fmt.Errorf("scan hosted hold: %w", err)
		}
		hold.Pool = model.PoolName(pool)
		out = append(out, hold)
	}
	return out, rows.Err()
}

func (p *Postgres) CountActive(pool model.PoolName, backend model.BackendName) int {
	var active int
	err := p.db.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE pool = $1 AND backend = $2 AND state IN ('reserved', 'ready', 'warm')
`, string(pool), string(backend)).Scan(&active)
	if err != nil {
		return 0
	}
	return active
}

func (p *Postgres) CountBackendActive(backend model.BackendName) int {
	var active int
	err := p.db.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE backend = $1 AND state IN ('reserved', 'ready', 'warm')
`, string(backend)).Scan(&active)
	if err != nil {
		return 0
	}
	return active
}

func (p *Postgres) CountTenantActive(pool model.PoolName, tenant string) int {
	var active int
	err := p.db.QueryRow(`
SELECT COUNT(*) FROM uecb_allocations
WHERE pool = $1 AND tenant = $2 AND state IN ('reserved', 'ready', 'warm')
`, string(pool), normalizeTenant(tenant)).Scan(&active)
	if err != nil {
		return 0
	}
	return active
}

func (p *Postgres) PruneTerminal(now time.Time, retention time.Duration) (int, error) {
	if retention <= 0 {
		return 0, nil
	}
	cutoff := now.Add(-retention)
	rows, err := p.db.Query(`SELECT id, payload FROM uecb_allocations`)
	if err != nil {
		return 0, fmt.Errorf("list allocations for prune: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return 0, err
		}
		var status model.AllocationStatus
		if err := json.Unmarshal(payload, &status); err != nil {
			continue
		}
		if !isTerminalState(status.State) {
			continue
		}
		anchor := allocationAgeAnchor(status)
		if anchor.IsZero() || !anchor.After(cutoff) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	deleted := 0
	for _, id := range ids {
		if err := p.Delete(id); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (p *Postgres) Ping(ctx context.Context) error {
	return p.db.PingContext(ctx)
}

func (p *Postgres) Close() error {
	if p.db == nil {
		return nil
	}
	return p.db.Close()
}

func (p *Postgres) TryAcquireLeadership(ctx context.Context, name, identity string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var holder string
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `
SELECT holder, expires_at FROM uecb_leader_leases WHERE name = $1 FOR UPDATE
`, name).Scan(&holder, &expiresAt)
	now := time.Now()
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `
INSERT INTO uecb_leader_leases (name, holder, expires_at) VALUES ($1, $2, $3)
`, name, identity, now.Add(ttl))
		if err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if err != nil {
		return false, err
	}
	if expiresAt.After(now) && holder != identity {
		return false, nil
	}
	_, err = tx.ExecContext(ctx, `
UPDATE uecb_leader_leases SET holder = $2, expires_at = $3 WHERE name = $1
`, name, identity, now.Add(ttl))
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (p *Postgres) ReleaseLeadership(ctx context.Context, name, identity string) error {
	_, err := p.db.ExecContext(ctx, `
DELETE FROM uecb_leader_leases WHERE name = $1 AND holder = $2
`, name, identity)
	return err
}

func (p *Postgres) LoadAdmissionState(ctx context.Context) (AdmissionStateDocument, error) {
	var payload []byte
	err := p.db.QueryRowContext(ctx, `SELECT payload FROM uecb_admission_state WHERE id = 1`).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return AdmissionStateDocument{
			Circuits: map[string]AdmissionCircuitState{},
			Limits:   map[string]AdmissionRateLimit{},
			Budgets:  map[string]AdmissionBudgetState{},
		}, nil
	}
	if err != nil {
		return AdmissionStateDocument{}, err
	}
	var doc AdmissionStateDocument
	if err := json.Unmarshal(payload, &doc); err != nil {
		return AdmissionStateDocument{}, err
	}
	if doc.Circuits == nil {
		doc.Circuits = map[string]AdmissionCircuitState{}
	}
	if doc.Limits == nil {
		doc.Limits = map[string]AdmissionRateLimit{}
	}
	if doc.Budgets == nil {
		doc.Budgets = map[string]AdmissionBudgetState{}
	}
	return doc, nil
}

func (p *Postgres) SaveAdmissionState(ctx context.Context, doc AdmissionStateDocument) error {
	if doc.Circuits == nil {
		doc.Circuits = map[string]AdmissionCircuitState{}
	}
	if doc.Limits == nil {
		doc.Limits = map[string]AdmissionRateLimit{}
	}
	if doc.Budgets == nil {
		doc.Budgets = map[string]AdmissionBudgetState{}
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `
INSERT INTO uecb_admission_state (id, payload, updated_at) VALUES (1, $1, NOW())
ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW()
`, payload)
	return err
}

func (p *Postgres) getForUpdate(tx *sql.Tx, id string) (model.AllocationStatus, bool, error) {
	var payload []byte
	err := tx.QueryRow(`SELECT payload FROM uecb_allocations WHERE id = $1 FOR UPDATE`, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return model.AllocationStatus{}, false, nil
	}
	if err != nil {
		return model.AllocationStatus{}, false, err
	}
	var status model.AllocationStatus
	if err := json.Unmarshal(payload, &status); err != nil {
		return model.AllocationStatus{}, false, err
	}
	return status, true, nil
}

func (p *Postgres) saveTx(tx *sql.Tx, status model.AllocationStatus) error {
	status = stampFinished(status, time.Now())
	payload, err := json.Marshal(status)
	if err != nil {
		return err
	}
	tenant := normalizeTenant(status.Tenant)
	workflowJobID := allocationWorkflowJobID(status)
	_, err = tx.Exec(`
INSERT INTO uecb_allocations (id, workflow_job_id, pool, backend, state, tenant, payload, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
ON CONFLICT (id) DO UPDATE SET
  workflow_job_id = EXCLUDED.workflow_job_id,
  pool = EXCLUDED.pool,
  backend = EXCLUDED.backend,
  state = EXCLUDED.state,
  tenant = EXCLUDED.tenant,
  payload = EXCLUDED.payload,
  updated_at = NOW()
`, status.ID, workflowJobID, string(status.Pool), string(status.SelectedBackend), string(status.State), tenant, payload)
	return err
}

func allocationWorkflowJobID(status model.AllocationStatus) any {
	if status.Request == nil || status.Request.WorkflowJobID == 0 {
		return nil
	}
	return status.Request.WorkflowJobID
}

func (p *Postgres) EnqueueWebhook(ctx context.Context, deliveryID string, payload []byte) error {
	_, err := p.db.ExecContext(ctx, `
INSERT INTO uecb_webhook_inbox (delivery_id, payload) VALUES ($1, $2)
ON CONFLICT (delivery_id) DO NOTHING
`, deliveryID, payload)
	if err != nil {
		return fmt.Errorf("enqueue webhook: %w", err)
	}
	return nil
}

func (p *Postgres) ClaimWebhooks(ctx context.Context, limit int, lease time.Duration) ([]WebhookDelivery, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := p.db.QueryContext(ctx, `
UPDATE uecb_webhook_inbox SET locked_until = NOW() + ($1 * INTERVAL '1 microsecond'), attempts = attempts + 1
WHERE id IN (
  SELECT id FROM uecb_webhook_inbox WHERE locked_until <= NOW()
  ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED
)
RETURNING id, delivery_id, payload, attempts, received_at
`, lease.Microseconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("claim webhooks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WebhookDelivery
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(&d.ID, &d.DeliveryID, &d.Payload, &d.Attempts, &d.ReceivedAt); err != nil {
			return nil, fmt.Errorf("scan webhook: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (p *Postgres) AckWebhook(ctx context.Context, id int64) error {
	if _, err := p.db.ExecContext(ctx, `DELETE FROM uecb_webhook_inbox WHERE id = $1`, id); err != nil {
		return fmt.Errorf("ack webhook: %w", err)
	}
	return nil
}
