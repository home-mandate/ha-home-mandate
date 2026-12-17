// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Idempotency keys of direct actions (SPEC-v0 section 11.1 item 12, table direct_keys):
// the same key of the same agent within KeyTTL returns the outcome of the first call and
// sends nothing again. A key is claimed (running) and committed before Home Assistant is
// called and settled with the outcome when the call was sent, or may have been; a call
// that sent nothing releases it, so that the same key may be used again. One still
// running at start is failed/outcome_unknown (Recover). Approval requests keep their key
// in the approval journal.

// KeyTTL is how long a key names its call, from the first call.
const KeyTTL = 24 * time.Hour

// Statuses of a key: running until the execution has ended, then as the agent was told.
const (
	KeyRunning     = "running"
	KeyExecuted    = "executed"
	KeyFailed      = "failed"
	KeyDenied      = "denied"
	KeyUnavailable = "unavailable"
)

// Keyed is the direct action a key names.
type Keyed struct {
	EntityID     string
	ParamsDigest string
	Status       string
	// Error is the code after the status, as the agent was told; empty if none.
	Error string
	// At is when the execution ended; while running, when it started.
	At time.Time
}

var (
	// ErrKeyTaken means the key already names a call that has not expired.
	ErrKeyTaken = errors.New("intent: idempotency key taken")
	// ErrKeyNotRunning means Settle found no running key to settle: it was removed with its
	// agent or as expired meanwhile, or settled already. The outcome was not stored.
	ErrKeyNotRunning = errors.New("intent: idempotency key not running")
)

// Key returns the call the key of clientID names at now; not found once it is KeyTTL
// old.
func (s *Store) Key(ctx context.Context, clientID, key string, now time.Time) (Keyed, bool, error) {
	var k Keyed
	var created string
	var ended sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT entity_id, params_digest, status, error, created_at, ended_at FROM direct_keys
		WHERE client_id = ? AND idempotency_key = ? AND created_at > ?`, clientID, key, format(now.Add(-KeyTTL))).
		Scan(&k.EntityID, &k.ParamsDigest, &k.Status, &k.Error, &created, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return Keyed{}, false, nil
	}
	if err != nil {
		return Keyed{}, false, fmt.Errorf("%w: %w", ErrStore, err)
	}
	at := created
	if ended.Valid {
		at = ended.String
	}
	if k.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
		return Keyed{}, false, fmt.Errorf("%w: %w", ErrStore, err)
	}
	return k, true, nil
}

// Claim ties key of clientID to the call (entity and fingerprint) as running, before it
// is executed; a row of the key that expired is replaced. ErrKeyTaken if the key names
// a call that has not expired.
func (s *Store) Claim(ctx context.Context, clientID, key, entityID, digest string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO direct_keys (client_id, idempotency_key, entity_id, params_digest, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (client_id, idempotency_key) DO UPDATE SET entity_id = excluded.entity_id,
			params_digest = excluded.params_digest, status = excluded.status, error = '', created_at = excluded.created_at,
			ended_at = NULL
		WHERE direct_keys.created_at <= ?`,
		clientID, key, entityID, digest, KeyRunning, format(now), format(now.Add(-KeyTTL)))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if n != 1 {
		return ErrKeyTaken
	}
	return nil
}

// Settle records the outcome of the call key of clientID names: status (not running) and
// the code after it. ErrKeyNotRunning if the key is not running (any more).
func (s *Store) Settle(ctx context.Context, clientID, key, status, code string, now time.Time) error {
	if status == KeyRunning {
		return fmt.Errorf("%w: a call settles with its outcome, not %s", ErrStore, status)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE direct_keys SET status = ?, error = ?, ended_at = ?
		WHERE client_id = ? AND idempotency_key = ? AND status = ?`, status, code, format(now), clientID, key, KeyRunning)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if n == 0 {
		return ErrKeyNotRunning
	}
	return nil
}

// Release frees key of clientID while it is running, for a call that sent nothing to
// Home Assistant: the key then names nothing, and the next call with it is a new one. A
// settled key is kept.
func (s *Store) Release(ctx context.Context, clientID, key string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM direct_keys WHERE client_id = ? AND idempotency_key = ? AND status = ?`,
		clientID, key, KeyRunning); err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	return nil
}

// ExpireKeys deletes the keys that are KeyTTL old at now and returns how many.
func (s *Store) ExpireKeys(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM direct_keys WHERE created_at <= ?`, format(now.Add(-KeyTTL)))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrStore, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// recoverKeys sets every key still running, whose process ended during the execution, to
// failed/outcome_unknown and returns how many.
func (s *Store) recoverKeys(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE direct_keys SET status = ?, error = ?, ended_at = ? WHERE status = ?`,
		KeyFailed, ErrorOutcomeUnknown, format(s.now()), KeyRunning)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrStore, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// format writes a time as the intents do: UTC with milliseconds, so text order is time
// order.
func format(t time.Time) string {
	return t.UTC().Format(timeFormat)
}
