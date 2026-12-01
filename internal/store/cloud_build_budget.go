package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const cloudBuildMonthlyLimit = 2500 * 60

// CloudBuildBudgetSchema is opt-in and intentionally NOT installed by the
// broker startup path. No provider or live ledger is wired by this package.
const CloudBuildBudgetSchema = `
CREATE TABLE uecb_cloud_build_accounts (
 account TEXT PRIMARY KEY, active_window TEXT
);
CREATE TABLE uecb_cloud_build_windows (
 account TEXT NOT NULL REFERENCES uecb_cloud_build_accounts(account),
 window_id TEXT NOT NULL, opens TIMESTAMPTZ NOT NULL, closes TIMESTAMPTZ NOT NULL,
 checked TIMESTAMPTZ NOT NULL, proof_expiry TIMESTAMPTZ NOT NULL,
 allowance INTEGER NOT NULL CHECK (allowance BETWEEN 0 AND 150000),
 PRIMARY KEY(account, window_id),
 CHECK (opens < closes AND opens <= checked AND checked < proof_expiry AND proof_expiry <= closes)
);
CREATE TABLE uecb_cloud_build_holds (
 attempt_id TEXT PRIMARY KEY, account TEXT NOT NULL, window_id TEXT NOT NULL,
 request_sha BYTEA NOT NULL CHECK (octet_length(request_sha) = 32),
 billable INTEGER NOT NULL CHECK (billable BETWEEN 1 AND 1200),
 queue INTEGER NOT NULL CHECK (queue BETWEEN 1 AND 300),
 phase TEXT NOT NULL CHECK (phase IN ('reserved','submitting')),
 FOREIGN KEY(account, window_id) REFERENCES uecb_cloud_build_windows(account,window_id)
);
CREATE INDEX uecb_cloud_build_holds_account_window ON uecb_cloud_build_holds(account,window_id);
CREATE TABLE uecb_cloud_build_worker_claims (
 attempt_id TEXT PRIMARY KEY REFERENCES uecb_cloud_build_holds(attempt_id),
 build_name TEXT NOT NULL UNIQUE,
 worker_subject TEXT NOT NULL UNIQUE
);
`

var (
	ErrCloudBuildClosed   = errors.New("cloud build allowance unavailable")
	ErrCloudBuildBudget   = errors.New("cloud build allowance exhausted")
	ErrCloudBuildConflict = errors.New("cloud build immutable identity differs")
	ErrCloudBuildClaimed  = errors.New("cloud build attempt was already claimed")
	cloudBuildAccount     = regexp.MustCompile(`^billingAccounts/[A-F0-9]{6}-[A-F0-9]{6}-[A-F0-9]{6}$`)
	cloudBuildToken       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// CloudBuildWindow is supplied by a trusted accounting authority, not a job,
// environment variable, metrics exporter or an unverified billing report.
// This store validates the lease and continuity, not policy provenance.
type CloudBuildWindow struct {
	Account, ID                         string
	Opens, Closes, Checked, ProofExpiry time.Time
	AllowanceSeconds                    int
}

// CloudBuildHold binds one globally unique send attempt to one canonical
// request including project, location, immutable shape and provider origin.
// Seconds must be independently bounded; they are not derived from HTTP data.
type CloudBuildHold struct {
	Attempt, Account, WindowID    string
	RequestSHA                    [32]byte
	BillableSeconds, QueueSeconds int
}

// CloudBuildBudget serializes all replicas on the PostgreSQL account row.
// It has no in-memory fallback, no refund/settlement, and no retry of a claim.
// After any submission, even a successful one, rollover is refused until a
// future reviewed provider receipt path exists. This is intentionally dark:
// trusted receipt/policy verification, account exclusivity, point-in-time
// restore fencing, and provider acceptance timing are not implemented.
type CloudBuildBudget struct{ db *sql.DB }

func NewCloudBuildBudget(db *sql.DB) (*CloudBuildBudget, error) {
	if db == nil {
		return nil, ErrCloudBuildClosed
	}
	return &CloudBuildBudget{db: db}, nil
}

func cloudBuildWindowValid(w CloudBuildWindow, now time.Time) bool {
	duration := w.Closes.Sub(w.Opens)
	return cloudBuildAccount.MatchString(w.Account) && cloudBuildToken.MatchString(w.ID) &&
		w.AllowanceSeconds >= 0 && w.AllowanceSeconds <= cloudBuildMonthlyLimit &&
		duration >= 27*24*time.Hour && duration <= 32*24*time.Hour &&
		!w.Checked.Before(w.Opens) && !now.Before(w.Checked) &&
		now.Before(w.ProofExpiry) && !w.ProofExpiry.After(w.Closes) &&
		w.ProofExpiry.Sub(w.Checked) <= 5*time.Minute
}

func (h CloudBuildHold) valid() bool {
	return cloudBuildToken.MatchString(h.Attempt) && cloudBuildAccount.MatchString(h.Account) &&
		cloudBuildToken.MatchString(h.WindowID) && h.RequestSHA != ([32]byte{}) &&
		h.BillableSeconds > 0 && h.BillableSeconds <= 1200 &&
		h.QueueSeconds > 0 && h.QueueSeconds <= 300
}

func cloudBuildDeadline(w CloudBuildWindow, h CloudBuildHold, now time.Time) (time.Time, error) {
	if !cloudBuildWindowValid(w, now) || w.Account != h.Account || w.ID != h.WindowID {
		return time.Time{}, ErrCloudBuildClosed
	}
	deadline := w.Closes.Add(-time.Duration(h.BillableSeconds+h.QueueSeconds) * time.Second)
	if w.ProofExpiry.Before(deadline) {
		deadline = w.ProofExpiry
	}
	if !now.Before(deadline) {
		return time.Time{}, ErrCloudBuildClosed
	}
	return deadline, nil
}

func cloudBuildLock(ctx context.Context, tx *sql.Tx, account string) (sql.NullString, time.Time, error) {
	var active sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT active_window FROM uecb_cloud_build_accounts WHERE account=$1 FOR UPDATE`, account).Scan(&active); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrCloudBuildClosed
		}
		return active, time.Time{}, err
	}
	var now time.Time
	// Read the clock after waiting for the lock rather than using transaction
	// start time; delayed contenders must not acquire permission after expiry.
	err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return active, now, err
}

func cloudBuildReadWindow(ctx context.Context, tx *sql.Tx, account, id string) (CloudBuildWindow, error) {
	w := CloudBuildWindow{Account: account, ID: id}
	err := tx.QueryRowContext(ctx, `SELECT opens,closes,checked,proof_expiry,allowance
FROM uecb_cloud_build_windows WHERE account=$1 AND window_id=$2`, account, id).
		Scan(&w.Opens, &w.Closes, &w.Checked, &w.ProofExpiry, &w.AllowanceSeconds)
	return w, err
}

// OpenWindow accepts an explicitly issued current envelope. Refreshing the
// same window can only lower its ceiling and cannot retime its boundaries.
// No UTC-calendar reset happens inside this store. An earlier submission that
// could still incur charges blocks opening another window.
func (s *CloudBuildBudget) OpenWindow(ctx context.Context, w CloudBuildWindow) error {
	if !cloudBuildAccount.MatchString(w.Account) || !cloudBuildToken.MatchString(w.ID) {
		return ErrCloudBuildClosed
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO uecb_cloud_build_accounts(account) VALUES($1) ON CONFLICT DO NOTHING`, w.Account); err != nil {
		return err
	}
	active, now, err := cloudBuildLock(ctx, tx, w.Account)
	if err != nil {
		return err
	}
	// PostgreSQL timestamps have microsecond resolution. Normalize before any
	// lease/identity comparison so database rounding cannot enlarge the window.
	w.Opens, w.Closes = w.Opens.Truncate(time.Microsecond), w.Closes.Truncate(time.Microsecond)
	w.Checked, w.ProofExpiry = w.Checked.Truncate(time.Microsecond), w.ProofExpiry.Truncate(time.Microsecond)
	if !cloudBuildWindowValid(w, now) {
		return ErrCloudBuildClosed
	}
	if active.Valid {
		prev, e := cloudBuildReadWindow(ctx, tx, w.Account, active.String)
		if e != nil {
			return e
		}
		if prev.ID == w.ID {
			if !w.Opens.Equal(prev.Opens) || !w.Closes.Equal(prev.Closes) ||
				w.Checked.Before(prev.Checked) || w.AllowanceSeconds > prev.AllowanceSeconds ||
				(w.Checked.Equal(prev.Checked) && w.ProofExpiry.After(prev.ProofExpiry)) {
				return ErrCloudBuildConflict
			}
			_, err = tx.ExecContext(ctx, `UPDATE uecb_cloud_build_windows
SET checked=$3,proof_expiry=$4,allowance=$5 WHERE account=$1 AND window_id=$2`,
				w.Account, w.ID, w.Checked, w.ProofExpiry, w.AllowanceSeconds)
			if err != nil {
				return err
			}
			return tx.Commit()
		}
		if w.Opens.Before(prev.Closes) {
			return ErrCloudBuildConflict
		}
		var unresolved bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM uecb_cloud_build_holds
WHERE account=$1 AND phase='submitting')`, w.Account).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved {
			return ErrCloudBuildClosed
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO uecb_cloud_build_windows
(account, window_id, opens, closes, checked, proof_expiry, allowance)
VALUES($1,$2,$3,$4,$5,$6,$7)`, w.Account, w.ID, w.Opens, w.Closes, w.Checked, w.ProofExpiry, w.AllowanceSeconds)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE uecb_cloud_build_accounts SET active_window=$2 WHERE account=$1`, w.Account, w.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// Reserve records an immutable hold, or checks an existing exact identity.
// Returning nil never authorizes a send. Only a successful Claim does.
func (s *CloudBuildBudget) Reserve(ctx context.Context, h CloudBuildHold) error {
	_, err := s.record(ctx, h, false)
	return err
}

// Claim moves an exact, live hold to submitting once and returns the latest
// local time to *start* the send. Commit failure grants no permission even
// when PostgreSQL may have committed. A crash or ambiguous send thereafter
// never refunds or grants another claim. This is not a provider receipt.
func (s *CloudBuildBudget) Claim(ctx context.Context, h CloudBuildHold) (time.Time, error) {
	return s.record(ctx, h, true)
}

func (s *CloudBuildBudget) record(ctx context.Context, h CloudBuildHold, claim bool) (time.Time, error) {
	if !h.valid() {
		return time.Time{}, ErrCloudBuildClosed
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	active, now, err := cloudBuildLock(ctx, tx, h.Account)
	if err != nil {
		return time.Time{}, err
	}
	if !active.Valid || active.String != h.WindowID {
		return time.Time{}, ErrCloudBuildClosed
	}
	w, err := cloudBuildReadWindow(ctx, tx, h.Account, h.WindowID)
	if err != nil {
		return time.Time{}, err
	}
	deadline, err := cloudBuildDeadline(w, h, now)
	if err != nil {
		return time.Time{}, err
	}
	var account, window, phase string
	var digest []byte
	var billable, queue int
	err = tx.QueryRowContext(ctx, `SELECT account,window_id,request_sha,billable,queue,phase
FROM uecb_cloud_build_holds WHERE attempt_id=$1`, h.Attempt).Scan(&account, &window, &digest, &billable, &queue, &phase)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	if exists && (account != h.Account || window != h.WindowID || !bytes.Equal(digest, h.RequestSHA[:]) ||
		billable != h.BillableSeconds || queue != h.QueueSeconds) {
		return time.Time{}, ErrCloudBuildConflict
	}
	if claim && (!exists || phase != "reserved") {
		if exists {
			return time.Time{}, ErrCloudBuildClaimed
		}
		return time.Time{}, ErrCloudBuildClosed
	}
	if !claim && exists {
		return time.Time{}, tx.Commit()
	}
	var used int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(billable),0) FROM uecb_cloud_build_holds
WHERE account=$1 AND window_id=$2`, h.Account, h.WindowID).Scan(&used)
	if err != nil {
		return time.Time{}, err
	}
	if !claim {
		used += int64(h.BillableSeconds)
	}
	if used > int64(w.AllowanceSeconds) {
		return time.Time{}, ErrCloudBuildBudget
	}
	if claim {
		result, e := tx.ExecContext(ctx, `UPDATE uecb_cloud_build_holds SET phase='submitting'
WHERE attempt_id=$1 AND account=$2 AND window_id=$3 AND phase='reserved' AND clock_timestamp() < $4`, h.Attempt, h.Account, h.WindowID, deadline)
		if e != nil {
			return time.Time{}, e
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return time.Time{}, fmt.Errorf("cloud build claim rejected: %w", ErrCloudBuildClosed)
		}
	} else {
		result, e := tx.ExecContext(ctx, `INSERT INTO uecb_cloud_build_holds
(attempt_id,account,window_id,request_sha,billable,queue,phase)
VALUES($1,$2,$3,$4,$5,$6,'reserved') ON CONFLICT DO NOTHING`,
			h.Attempt, h.Account, h.WindowID, h.RequestSHA[:], h.BillableSeconds, h.QueueSeconds)
		if e != nil {
			return time.Time{}, e
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return time.Time{}, ErrCloudBuildConflict
		}
	}
	if err = tx.Commit(); err != nil {
		return time.Time{}, err
	}
	if claim {
		return deadline, nil
	}
	return time.Time{}, nil
}
