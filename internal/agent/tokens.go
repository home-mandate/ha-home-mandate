// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
)

// Token lifetimes (ARCHITECTURE section 6).
const (
	AccessTokenTTL  = 10 * time.Minute
	RefreshTokenTTL = 30 * 24 * time.Hour
	// RefreshGracePeriod is how long after its rotation a refresh token may be presented
	// again without counting as reuse: a client that retries or refreshes from several
	// workers at once gets another pair instead of losing the family (#71).
	RefreshGracePeriod = 10 * time.Second
)

var (
	// ErrInvalidGrant means a refresh token is unknown, malformed, expired, revoked,
	// reused, bound to another resource, or its agent is revoked.
	ErrInvalidGrant = errors.New("agent: invalid grant")
	// ErrRefreshReused means a rotated refresh token was presented again; its whole
	// family has been revoked. It is also an ErrInvalidGrant.
	ErrRefreshReused = fmt.Errorf("%w: refresh token reused", ErrInvalidGrant)
	// ErrRefreshWrongClient means a refresh token was presented by another OAuth client
	// than the agent's; nothing is revoked. It is also an ErrInvalidGrant.
	ErrRefreshWrongClient = fmt.Errorf("%w: refresh token of another client", ErrInvalidGrant)
	// ErrEmergencyStop means no tokens are issued while the emergency stop is active.
	ErrEmergencyStop = errors.New("agent: emergency stop active")
)

const (
	accessPrefix  = "hma_"
	refreshPrefix = "hmr_"
	tokenBytes    = 32

	kindAccess  = "access"
	kindRefresh = "refresh"

	settingEmergencyStop = "emergency_stop"
	// settingEmergencyStopBy is who switched the stop on; written with it.
	settingEmergencyStopBy = "emergency_stop_by"
	stopOn                 = "on"
	stopOff                = "off"

	errRefreshReused      = "refresh_token_reused"
	errRefreshWrongClient = "refresh_token_wrong_client"
)

var tokenLen = len(accessPrefix) + base64.RawURLEncoding.EncodedLen(tokenBytes)

// TokenPair is the result of issuing or refreshing: an access token valid until
// ExpiresAt and a refresh token for the next pair. Both are returned once and never
// stored.
type TokenPair struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	// Repeated marks a pair issued for a refresh token presented again within
	// RefreshGracePeriod.
	Repeated bool
	// JKT is the thumbprint of the DPoP key the pair is bound to (token_type DPoP);
	// empty for Bearer tokens.
	JKT string
}

// IssueTokens starts a new token family for an active agent, bound to resource.
func (s *Store) IssueTokens(ctx context.Context, clientID, resource string) (TokenPair, error) {
	var p TokenPair
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = s.IssueTokensTx(ctx, tx, clientID, resource)
		return err
	})
	return p, err
}

// IssueTokensTx is IssueTokens inside tx, so that admitting an agent and issuing its
// first tokens commit together.
func (s *Store) IssueTokensTx(ctx context.Context, tx *sql.Tx, clientID, resource string) (TokenPair, error) {
	if resource == "" {
		return TokenPair{}, errors.New("agent: tokens need a resource")
	}
	stopped, err := emergencyStop(ctx, tx)
	if err != nil {
		return TokenPair{}, err
	}
	if stopped {
		return TokenPair{}, ErrEmergencyStop
	}
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM agents WHERE client_id = ?`, clientID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return TokenPair{}, ErrNotFound
	}
	if err != nil {
		return TokenPair{}, fmt.Errorf("agent: read: %w", err)
	}
	if status != StatusActive {
		return TokenPair{}, ErrRevoked
	}
	return s.insertPair(ctx, tx, clientID, newFamilyID(), resource, "")
}

// insertPair stores a new pair of the family, bound to the DPoP key jkt if it is set.
func (s *Store) insertPair(ctx context.Context, tx *sql.Tx, clientID, family, resource, jkt string) (TokenPair, error) {
	now := s.clock()
	p := TokenPair{AccessToken: newToken(accessPrefix), RefreshToken: newToken(refreshPrefix), ExpiresAt: now.Add(AccessTokenTTL), JKT: jkt}
	for _, t := range []struct {
		token, kind string
		ttl         time.Duration
	}{{p.AccessToken, kindAccess, AccessTokenTTL}, {p.RefreshToken, kindRefresh, RefreshTokenTTL}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tokens (token_hash, kind, client_id, family_id, resource, created_at, expires_at, dpop_jkt)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, hashToken(t.token), t.kind, clientID, family, resource,
			now.Format(timeFormat), now.Add(t.ttl).Format(timeFormat), nullable(jkt)); err != nil {
			return TokenPair{}, fmt.Errorf("agent: store token: %w", err)
		}
	}
	return p, nil
}

// Authenticate returns the agent an access token belongs to, if the token is valid for
// resource. jkt is the thumbprint of the key of the request's DPoP proof, checked by the
// caller, or empty for a Bearer token: a bound token needs a proof of its key, and an
// unbound token counts only as Bearer and only while its agent is not bound (dpop.go).
// Every failure is ErrUnauthorized, except database errors. The agent's status and the
// token's revocation are read on every call. The emergency stop does not count here: it
// blocks the agent's requests (each is denied with emergency_stop), not its sign-in, so
// that the agent can say why and need not sign in again.
func (s *Store) Authenticate(ctx context.Context, token, resource, jkt string) (Agent, error) {
	return s.authenticate(ctx, token, resource, jkt, false)
}

// StillAuthorized is Authenticate without the token's expiry: whether the access token
// that made an approval request still counts when the answer comes, possibly after the
// token expired (issue #27). A revocation of the token, its family or the agent, the
// emergency stop and another resource still fail.
//
// The DPoP proof belonged to the original request; the answer is checked against the
// token alone (issue #64).
func (s *Store) StillAuthorized(ctx context.Context, token, resource string) (Agent, error) {
	return s.authenticate(ctx, token, resource, "", true)
}

// authenticate checks token; for an answer it ignores the expiry, the DPoP key and counts
// the stop.
func (s *Store) authenticate(ctx context.Context, token, resource, jkt string, answer bool) (Agent, error) {
	if !wellFormed(token, accessPrefix) {
		return Agent{}, unauthorized(audit.AuthUnknown)
	}
	var a Agent
	var createdAt, kind, tokenResource, expiresAt, stop string
	var revokedAt, tokenJKT sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT a.client_id, a.display_name, a.status, a.created_at, a.created_by,
			a.oauth_client, a.client_verified, a.binding, t.kind, t.resource, t.expires_at, t.revoked_at, t.dpop_jkt,
			COALESCE((SELECT value FROM settings WHERE key = ?), ?)
		FROM tokens t JOIN agents a ON a.client_id = t.client_id WHERE t.token_hash = ?`,
		settingEmergencyStop, stopOff, hashToken(token)).
		Scan(&a.ClientID, &a.DisplayName, &a.Status, &createdAt, &a.CreatedBy, &a.OAuthClient, &a.ClientVerified, &a.Binding,
			&kind, &tokenResource, &expiresAt, &revokedAt, &tokenJKT, &stop)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, unauthorized(audit.AuthUnknown)
	}
	if err != nil {
		return Agent{}, fmt.Errorf("agent: authenticate: %w", err)
	}
	expires, err := time.Parse(timeFormat, expiresAt)
	switch {
	case err != nil || kind != kindAccess:
		return Agent{}, unauthorized(audit.AuthUnknown)
	case resource == "" || tokenResource != resource:
		return Agent{}, unauthorized(audit.AuthAudience)
	case a.Status != StatusActive:
		return Agent{}, unauthorized(audit.AuthRevoked)
	case revokedAt.Valid:
		return Agent{}, unauthorized(audit.AuthWithdrawn)
	case answer && stop != stopOff:
		return Agent{}, unauthorized(audit.AuthOther)
	case !answer && !s.clock().Before(expires):
		return Agent{}, unauthorized(audit.AuthExpired)
	case !answer && !keyFits(a.Binding, tokenJKT.String, jkt):
		// A bound token without the proof of its key, or an unbound one of a bound agent.
		if tokenJKT.Valid {
			return Agent{}, unauthorized(audit.AuthProof)
		}
		return Agent{}, unauthorized(audit.AuthUnboundRefused)
	}
	a.CreatedAt, _ = time.Parse(timeFormat, createdAt)
	return a, nil
}

// refreshRow is a refresh token with its agent.
type refreshRow struct {
	kind, clientID, name, family, resource, expiresAt, status, oauthClient, binding string
	usedAt, revokedAt                                                               sql.NullString
}

// Refresh rotates a refresh token: it can be used once and yields a new pair in the
// same family. It must be presented by the OAuth client the agent was admitted with;
// resource, if not empty, must be the one the family is bound to. Presenting a used
// refresh token revokes the whole family and is logged as auth.rejected
// (ErrRefreshReused), unless it comes within RefreshGracePeriod after the rotation: then
// it yields another pair in the family, marked Repeated. The client is checked first: a token presented by another client
// is logged as auth.rejected but revokes nothing (ErrRefreshWrongClient), so that a
// replay by someone else cannot cut the agent off.
//
// h is the DPoP key the request proved: a bound family is rotated only with a proof of
// its key, and an unbound one may become bound (dpop.go). A refusal for the key is
// ErrDPoPKey or ErrDPoPRequired, logged as auth.rejected, and changes nothing.
func (s *Store) Refresh(ctx context.Context, token, resource, oauthClient string, h Holder) (TokenPair, error) {
	if err := h.check(); err != nil {
		return TokenPair{}, err
	}
	if !wellFormed(token, refreshPrefix) {
		return TokenPair{}, ErrInvalidGrant
	}
	var p TokenPair
	var refused error // ErrRefreshReused or ErrRefreshWrongClient, after the commit
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var r refreshRow
		err := tx.QueryRowContext(ctx, `SELECT t.kind, t.client_id, a.display_name, t.family_id, t.resource, t.expires_at,
				a.status, a.oauth_client, a.binding, t.used_at, t.revoked_at
			FROM tokens t JOIN agents a ON a.client_id = t.client_id WHERE t.token_hash = ?`, hashToken(token)).
			Scan(&r.kind, &r.clientID, &r.name, &r.family, &r.resource, &r.expiresAt, &r.status, &r.oauthClient, &r.binding,
				&r.usedAt, &r.revokedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidGrant
		}
		if err != nil {
			return fmt.Errorf("agent: refresh: %w", err)
		}
		if r.kind != kindRefresh {
			return ErrInvalidGrant
		}
		if r.oauthClient != oauthClient {
			refused = ErrRefreshWrongClient
			return s.rejectRefresh(ctx, tx, r, errRefreshWrongClient)
		}
		jkt, fresh, err := s.decideKey(ctx, tx, r.family, r.binding, h, false)
		if err != nil {
			var dpopErr dpopRefusal
			if !errors.As(err, &dpopErr) {
				return err
			}
			refused = dpopErr.err
			return s.rejectRefresh(ctx, tx, r, dpopErr.code)
		}
		if r.usedAt.Valid {
			if !s.withinGrace(r.usedAt.String) {
				refused = ErrRefreshReused
				return s.revokeFamily(ctx, tx, r)
			}
			if err := s.checkRefresh(r, resource); err != nil {
				return err
			}
			if p, err = s.insertPair(ctx, tx, r.clientID, r.family, r.resource, jkt); err != nil {
				return err
			}
			p.Repeated = true
			return s.markBound(ctx, tx, r, jkt, fresh)
		}
		if err := s.checkRefresh(r, resource); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE tokens SET used_at = ? WHERE token_hash = ? AND used_at IS NULL`,
			s.clock().Format(timeFormat), hashToken(token))
		if err != nil {
			return fmt.Errorf("agent: refresh: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrInvalidGrant // cannot happen with serialized write transactions
		}
		if p, err = s.insertPair(ctx, tx, r.clientID, r.family, r.resource, jkt); err != nil {
			return err
		}
		return s.markBound(ctx, tx, r, jkt, fresh)
	})
	if err == nil && refused != nil {
		return TokenPair{}, refused
	}
	return p, err
}

// withinGrace reports whether a refresh token used at usedAt is still within
// RefreshGracePeriod. An unreadable time counts as outside.
func (s *Store) withinGrace(usedAt string) bool {
	used, err := time.Parse(timeFormat, usedAt)
	return err == nil && !s.clock().After(used.Add(RefreshGracePeriod))
}

// checkRefresh rejects a refresh token that may not be rotated.
func (s *Store) checkRefresh(r refreshRow, resource string) error {
	expires, err := time.Parse(timeFormat, r.expiresAt)
	if err != nil || r.revokedAt.Valid || r.status != StatusActive || !s.clock().Before(expires) ||
		resource != "" && resource != r.resource {
		return ErrInvalidGrant
	}
	return nil
}

// revokeFamily revokes every token of a family after a refresh token was reused.
func (s *Store) revokeFamily(ctx context.Context, tx *sql.Tx, r refreshRow) error {
	res, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE family_id = ? AND revoked_at IS NULL`,
		s.clock().Format(timeFormat), r.family)
	if err != nil {
		return fmt.Errorf("agent: revoke token family: %w", err)
	}
	if err := s.rejectRefresh(ctx, tx, r, errRefreshReused); err != nil {
		return err
	}
	// The reuse ends every token of the grant (SPEC-v0 section 11.7 item 6); a family that
	// was ended before has nothing left to withdraw.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = s.log.AppendTx(ctx, tx, audit.Entry{Event: audit.EventCredentialsWithdrawn, Actor: &tokenSystem,
		Agent:       &audit.Agent{ClientID: r.clientID, DisplayName: r.name},
		Credentials: &audit.Credentials{Scope: audit.CredentialsAgent, Cause: audit.WithdrawnRefreshReuse}})
	return err
}

// tokenSystem is the actor of what the token rules do without a human: withdrawing tokens
// after a reuse or a binding, binding an agent to its key.
var tokenSystem = audit.Actor{Kind: audit.ActorSystem, ID: "tokens"}

// authReasons are the reasons of auth.rejected (audit/v1) for the codes of a refused
// refresh or hand-out.
var authReasons = map[string]string{
	errRefreshWrongClient: audit.AuthClient,
	errRefreshReused:      audit.AuthWithdrawn,
	errInvalidDPoPProof:   audit.AuthProof,
	errDPoPRequired:       audit.AuthUnboundRefused,
}

// rejected is the auth.rejected entry of a refused token of r's agent with code.
func rejected(r refreshRow, code string) audit.Entry {
	reason, ok := authReasons[code]
	if !ok {
		reason = audit.AuthOther
	}
	return audit.Entry{Event: audit.EventAuthRejected, Agent: &audit.Agent{ClientID: r.clientID, DisplayName: r.name},
		Result: &audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAuthentication, Error: code},
		Auth:   &audit.Auth{Reason: reason}}
}

// rejectRefresh logs a refused refresh token of r's agent as auth.rejected.
func (s *Store) rejectRefresh(ctx context.Context, tx *sql.Tx, r refreshRow, code string) error {
	_, err := s.log.AppendTx(ctx, tx, rejected(r, code))
	return err
}

// EmergencyStopActive reports whether the emergency stop is active. It reads outside a
// transaction: every transaction takes the write lock (internal/store), and who has to know
// about the stop must not wait for a writer.
func (s *Store) EmergencyStopActive(ctx context.Context) (bool, error) {
	return emergencyStop(ctx, s.db)
}

// SetEmergencyStop activates or releases the emergency stop and reports whether that
// changed anything. While it is active every request of every agent is denied; tokens
// stay, so that after the release the agents carry on without signing in again. Who
// suspects a stolen token uses WithdrawAllTokens.
func (s *Store) SetEmergencyStop(ctx context.Context, on bool, by audit.Actor) (bool, error) {
	return s.setEmergencyStop(ctx, on, false, by)
}

// WithdrawAllTokens activates the emergency stop, if it is not active yet, and revokes
// every token at once, also when it was active already. Releasing the stop does not restore
// them: agents have to sign in again, and a human reconnects them. It reports whether the
// stop was switched.
func (s *Store) WithdrawAllTokens(ctx context.Context, by audit.Actor) (bool, error) {
	return s.setEmergencyStop(ctx, true, true, by)
}

func (s *Store) setEmergencyStop(ctx context.Context, on, withdraw bool, by audit.Actor) (bool, error) {
	changed := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		now := s.clock().Format(timeFormat)
		var withdrawn int64
		if withdraw {
			res, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked_at = ? WHERE revoked_at IS NULL`, now)
			if err != nil {
				return fmt.Errorf("agent: revoke all tokens: %w", err)
			}
			if withdrawn, err = res.RowsAffected(); err != nil {
				return fmt.Errorf("agent: revoke all tokens: %w", err)
			}
		}
		stopped, err := emergencyStop(ctx, tx)
		if err != nil {
			return err
		}
		if stopped != on {
			if err := s.switchStop(ctx, tx, on, now, by); err != nil {
				return err
			}
			changed = true
		}
		if withdrawn == 0 {
			return nil
		}
		// The tokens of every agent lost their validity with the stop (audit/v1).
		_, err = s.log.AppendTx(ctx, tx, audit.Entry{Event: audit.EventCredentialsWithdrawn, Actor: &by,
			Credentials: &audit.Credentials{Scope: audit.CredentialsAll, Cause: audit.WithdrawnEmergencyStop}})
		return err
	})
	return changed, err
}

// switchStop switches the emergency stop on or off and records it.
func (s *Store) switchStop(ctx context.Context, tx *sql.Tx, on bool, now string, by audit.Actor) error {
	value, event := stopOff, audit.EventEmergencyStopReleased
	if on {
		value, event = stopOn, audit.EventEmergencyStopActivated
	}
	for key, v := range map[string]string{settingEmergencyStop: value, settingEmergencyStopBy: by.ID} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, v, now); err != nil {
			return fmt.Errorf("agent: write emergency stop: %w", err)
		}
	}
	_, err := s.log.AppendTx(ctx, tx, audit.Entry{Event: event, Actor: &by})
	return err
}

// StopState is the emergency stop as the UI shows it.
type StopState struct {
	Active bool
	Since  time.Time // when it was switched on; zero while off
	By     string    // Home Assistant user ID (or local-admin) who switched it on
}

// EmergencyStopState returns whether the stop is on, since when and by whom. The time is
// that of its own setting, which outlives the 30 days of the audit log.
func (s *Store) EmergencyStopState(ctx context.Context) (StopState, error) {
	var value, updated string
	err := s.db.QueryRowContext(ctx, `SELECT value, updated_at FROM settings WHERE key = ?`, settingEmergencyStop).Scan(&value, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return StopState{}, nil
	}
	if err != nil {
		return StopState{}, fmt.Errorf("agent: read emergency stop: %w", err)
	}
	if value == stopOff {
		return StopState{}, nil
	}
	st := StopState{Active: true}
	st.Since, _ = time.Parse(timeFormat, updated)
	err = s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settingEmergencyStopBy).Scan(&st.By)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return StopState{}, fmt.Errorf("agent: read emergency stop: %w", err)
	}
	return st, nil
}

// rowQuerier is a transaction or the connection pool.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func emergencyStop(ctx context.Context, q rowQuerier) (bool, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, settingEmergencyStop).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("agent: read emergency stop: %w", err)
	}
	return value != stopOff, nil // anything but "off" counts as stopped
}

// PurgeExpiredTokens deletes tokens that expired before cutoff. Used refresh tokens are
// kept until they expire, so that their reuse is still detected.
func (s *Store) PurgeExpiredTokens(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE expires_at < ?`, cutoff.UTC().Format(timeFormat))
	if err != nil {
		return 0, fmt.Errorf("agent: purge tokens: %w", err)
	}
	return res.RowsAffected()
}

// newToken returns prefix + 256 bits from crypto/rand, base64url without padding.
func newToken(prefix string) string {
	var raw [tokenBytes]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read never fails (Go ≥ 1.24)
	return prefix + base64.RawURLEncoding.EncodeToString(raw[:])
}

func newFamilyID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// wellFormed checks prefix, length and alphabet before the database is asked.
func wellFormed(token, prefix string) bool {
	if len(token) != tokenLen || !strings.HasPrefix(token, prefix) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(token[len(prefix):])
	return err == nil && len(raw) == tokenBytes
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
