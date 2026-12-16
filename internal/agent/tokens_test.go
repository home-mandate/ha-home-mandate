// SPDX-License-Identifier: AGPL-3.0-or-later

package agent_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
)

const resource = "https://hm.example.org/mcp"

var t0 = time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)

// clock is a settable test clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func withClock(s *agent.Store) *clock {
	c := &clock{now: t0}
	s.SetClock(c.Now)
	return c
}

func issue(t testing.TB, s *agent.Store, clientID string) agent.TokenPair {
	t.Helper()
	p, err := s.IssueTokens(context.Background(), clientID, resource)
	if err != nil {
		t.Fatalf("IssueTokens: %v", err)
	}
	return p
}

func exported(t *testing.T, log *audit.Log) string {
	t.Helper()
	var buf strings.Builder
	if err := log.Export(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestIssueTokens(t *testing.T) {
	s, _, _ := newStore(t)
	withClock(s)
	a := register(t, s, "Voice assistant")
	p := issue(t, s, a.ClientID)
	if !strings.HasPrefix(p.AccessToken, "hma_") || len(p.AccessToken) != 47 ||
		!strings.HasPrefix(p.RefreshToken, "hmr_") || len(p.RefreshToken) != 47 {
		t.Errorf("tokens %q %q", p.AccessToken, p.RefreshToken)
	}
	if !p.ExpiresAt.Equal(t0.Add(agent.AccessTokenTTL)) || agent.AccessTokenTTL != 10*time.Minute ||
		agent.RefreshTokenTTL != 30*24*time.Hour {
		t.Errorf("expires %v", p.ExpiresAt)
	}
	got, err := s.Authenticate(context.Background(), p.AccessToken, resource, "")
	if err != nil || got.ClientID != a.ClientID {
		t.Errorf("Authenticate = %+v, %v", got, err)
	}
	if other := issue(t, s, a.ClientID); other.AccessToken == p.AccessToken || other.RefreshToken == p.RefreshToken {
		t.Error("tokens repeat")
	}
}

func TestIssueTokensRejects(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	a := register(t, s, "A")
	if _, err := s.IssueTokens(ctx, a.ClientID, ""); err == nil {
		t.Error("empty resource accepted")
	}
	if _, err := s.IssueTokens(ctx, "hm-client:nobody-00000000", resource); !errors.Is(err, agent.ErrNotFound) {
		t.Errorf("unknown agent: %v", err)
	}
	if err := s.Revoke(ctx, a.ClientID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueTokens(ctx, a.ClientID, resource); !errors.Is(err, agent.ErrRevoked) {
		t.Errorf("revoked agent: %v", err)
	}
}

func TestTokensAreStoredOnlyAsHashes(t *testing.T) {
	s, _, db := newStore(t)
	a := register(t, s, "Voice assistant")
	p := issue(t, s, a.ClientID)
	refreshed, err := s.Refresh(context.Background(), p.RefreshToken, resource, "", agent.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{p.AccessToken, p.RefreshToken, refreshed.AccessToken, refreshed.RefreshToken} {
		secret := token[4:]
		for _, table := range tables(t, db) {
			if n := dumpContains(t, db, table, secret); n != 0 {
				t.Errorf("token found in table %s", table)
			}
		}
	}
}

func tables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		names = append(names, name)
	}
	return names
}

// dumpContains counts values in table that contain needle, as text or as bytes.
func dumpContains(t *testing.T, db *sql.DB, table, needle string) int {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM "` + table + `"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	found := 0
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		_ = rows.Scan(ptrs...)
		for _, v := range values {
			switch x := v.(type) {
			case string:
				if strings.Contains(x, needle) {
					found++
				}
			case []byte:
				if strings.Contains(string(x), needle) {
					found++
				}
			}
		}
	}
	return found
}

// Negative catalog: no token, wrong scheme, expired, revoked, other resource → 401.
func TestAuthenticateRejects(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	a := register(t, s, "Voice assistant")
	p := issue(t, s, a.ClientID)
	valid := p.AccessToken
	// Each with the reason auth.rejected records (audit/v1, SPEC-v0 section 9.1).
	for name, tc := range map[string]struct{ token, resource, reason string }{
		"empty":               {"", resource, audit.AuthUnknown},
		"no prefix":           {valid[4:], resource, audit.AuthUnknown},
		"wrong prefix":        {"hmx_" + valid[4:], resource, audit.AuthUnknown},
		"refresh as access":   {p.RefreshToken, resource, audit.AuthUnknown},
		"access as refresh":   {"hmr_" + valid[4:], resource, audit.AuthUnknown},
		"unknown":             {"hma_" + strings.Repeat("A", 43), resource, audit.AuthUnknown},
		"truncated":           {valid[:len(valid)-1], resource, audit.AuthUnknown},
		"too long":            {valid + strings.Repeat("A", 4096), resource, audit.AuthUnknown},
		"other alphabet":      {"hma_" + strings.Repeat("+", 43), resource, audit.AuthUnknown},
		"with whitespace":     {valid + " ", resource, audit.AuthUnknown},
		"other resource":      {valid, "https://other.example.org/mcp", audit.AuthAudience},
		"resource with slash": {valid, resource + "/", audit.AuthAudience},
		"no resource":         {valid, "", audit.AuthAudience},
	} {
		_, err := s.Authenticate(ctx, tc.token, tc.resource, "")
		if !errors.Is(err, agent.ErrUnauthorized) || agent.ReasonOf(err) != tc.reason {
			t.Errorf("%s: Authenticate = %v (%s), want ErrUnauthorized (%s)", name, err, agent.ReasonOf(err), tc.reason)
		}
	}
}

// Why a token that was valid once is refused: expired, withdrawn, its agent revoked, or
// presented without the proof of its key.
func TestAuthenticateNamesTheReason(t *testing.T) {
	s, _, _ := newStore(t)
	c := withClock(s)
	ctx := context.Background()
	reason := func(token, jkt string) string {
		t.Helper()
		_, err := s.Authenticate(ctx, token, resource, jkt)
		if !errors.Is(err, agent.ErrUnauthorized) {
			t.Fatalf("Authenticate = %v, want ErrUnauthorized", err)
		}
		return agent.ReasonOf(err)
	}
	expired := issue(t, s, register(t, s, "Expired").ClientID)
	c.Set(t0.Add(10 * time.Minute))
	if got := reason(expired.AccessToken, ""); got != audit.AuthExpired {
		t.Errorf("expired: %s", got)
	}
	c.Set(t0)
	withdrawn := issue(t, s, register(t, s, "Withdrawn").ClientID)
	if _, err := s.WithdrawAllTokens(ctx, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetEmergencyStop(ctx, false, admin); err != nil {
		t.Fatal(err)
	}
	if got := reason(withdrawn.AccessToken, ""); got != audit.AuthWithdrawn {
		t.Errorf("withdrawn: %s", got)
	}
	revoked := register(t, s, "Revoked")
	revokedToken := issue(t, s, revoked.ClientID)
	if err := s.Revoke(ctx, revoked.ClientID, admin); err != nil {
		t.Fatal(err)
	}
	if got := reason(revokedToken.AccessToken, ""); got != audit.AuthRevoked {
		t.Errorf("agent revoked: %s", got)
	}
	bound := register(t, s, "Bound")
	pair := bind(t, s, issue(t, s, bound.ClientID), agent.Holder{JKT: keyA, Bind: true})
	if got := reason(pair.AccessToken, ""); got != audit.AuthProof {
		t.Errorf("bound token as a Bearer token: %s", got)
	}
	if got := reason(pair.AccessToken, keyB); got != audit.AuthProof {
		t.Errorf("bound token with another key: %s", got)
	}
	if got := agent.ReasonOf(errors.New("database gone")); got != audit.AuthOther {
		t.Errorf("another error: %s", got)
	}
}

func TestAccessTokenExpiresAfterTenMinutes(t *testing.T) {
	s, _, _ := newStore(t)
	c := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	c.Set(t0.Add(10*time.Minute - time.Second))
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); err != nil {
		t.Errorf("just before expiry: %v", err)
	}
	c.Set(t0.Add(10 * time.Minute))
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("at expiry: %v", err)
	}
}

func TestRefreshRotates(t *testing.T) {
	s, _, _ := newStore(t)
	c := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)

	c.Set(t0.Add(time.Hour))
	next, err := s.Refresh(ctx, p.RefreshToken, "", "", agent.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	if next.RefreshToken == p.RefreshToken || next.AccessToken == p.AccessToken || !next.ExpiresAt.Equal(t0.Add(time.Hour+10*time.Minute)) {
		t.Errorf("refreshed = %+v", next)
	}
	if got, err := s.Authenticate(ctx, next.AccessToken, resource, ""); err != nil || got.ClientID != a.ClientID {
		t.Errorf("new access token: %+v, %v", got, err)
	}
	// The resource of a refresh request must match the original one.
	if _, err := s.Refresh(ctx, next.RefreshToken, "https://other.example.org/mcp", "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("other resource: %v", err)
	}
	if _, err := s.Refresh(ctx, next.RefreshToken, resource, "", agent.Holder{}); err != nil {
		t.Errorf("same resource after a refused attempt: %v", err)
	}
}

func TestRefreshTokenExpiresAfterThirtyDays(t *testing.T) {
	s, _, _ := newStore(t)
	c := withClock(s)
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	c.Set(t0.Add(30 * 24 * time.Hour))
	if _, err := s.Refresh(context.Background(), p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("expired refresh token: %v", err)
	}
}

// Negative catalog: refresh token used twice → whole chain revoked.
func TestRefreshTokenReuseRevokesTheWholeChain(t *testing.T) {
	s, log, _ := newStore(t)
	clk := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	first := issue(t, s, a.ClientID)
	second, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	third, err := s.Refresh(ctx, second.RefreshToken, resource, "", agent.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	unrelated := issue(t, s, a.ClientID) // another family of the same agent

	// An attacker replays the first refresh token after the grace period.
	clk.Set(t0.Add(agent.RefreshGracePeriod + time.Second))
	if _, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) || !errors.Is(err, agent.ErrRefreshReused) {
		t.Fatalf("reuse = %v", err)
	}
	for name, token := range map[string]string{"first access": first.AccessToken, "second access": second.AccessToken, "third access": third.AccessToken} {
		if _, err := s.Authenticate(ctx, token, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
			t.Errorf("%s after reuse: %v", name, err)
		}
	}
	if _, err := s.Refresh(ctx, third.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("latest refresh token after reuse: %v", err)
	}
	if _, err := s.Authenticate(ctx, unrelated.AccessToken, resource, ""); err != nil {
		t.Errorf("other family affected: %v", err)
	}
	out := exported(t, log)
	if !strings.Contains(out, `"event":"auth.rejected"`) || !strings.Contains(out, `"error":"refresh_token_reused"`) ||
		!strings.Contains(out, `"client_id":"`+a.ClientID+`"`) {
		t.Errorf("audit log:\n%s", out)
	}
	// audit/v1: the replayed token had lost its validity, and the reuse ends the grant's
	// tokens, which the log records as withdrawn by the system (SPEC-v0 section 11.7 item 6).
	if !strings.Contains(out, `"auth":{"reason":"withdrawn"}`) ||
		strings.Count(out, `"credentials":{"cause":"refresh_reuse","scope":"agent"}`) != 1 {
		t.Errorf("audit/v1 entries of the reuse missing:\n%s", out)
	}
	// Presented once more, the token is refused again, but nothing is left to withdraw.
	if _, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrRefreshReused) {
		t.Fatalf("second reuse = %v", err)
	}
	if out := exported(t, log); strings.Count(out, `"cause":"refresh_reuse"`) != 1 || strings.Count(out, `"error":"refresh_token_reused"`) != 2 {
		t.Errorf("after the second reuse:\n%s", out)
	}
	if strings.Contains(out, first.RefreshToken[4:]) {
		t.Error("audit log contains the token")
	}
}

// Concurrent refreshes with the same token, as from a client that retries or runs several
// workers (#71): all fall within the grace period, all get a working pair in the family,
// and exactly one of them is the rotation proper.
func TestConcurrentRefreshesWithinTheGracePeriodAllSucceed(t *testing.T) {
	s, log, _ := newStore(t)
	withClock(s)
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	var wg sync.WaitGroup
	pairs := make([]agent.TokenPair, 8)
	errs := make([]error, len(pairs))
	for i := range errs {
		wg.Go(func() {
			pairs[i], errs[i] = s.Refresh(context.Background(), p.RefreshToken, resource, "", agent.Holder{})
		})
	}
	wg.Wait()
	repeated := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
		if pairs[i].Repeated {
			repeated++
		}
		if _, err := s.Authenticate(context.Background(), pairs[i].AccessToken, resource, ""); err != nil {
			t.Errorf("access token %d: %v", i, err)
		}
	}
	if repeated != len(pairs)-1 {
		t.Errorf("%d repeated, want %d", repeated, len(pairs)-1)
	}
	if strings.Contains(exported(t, log), `"event":"auth.rejected"`) {
		t.Error("a refresh within the grace period was logged as rejected")
	}
}

// A refresh token presented again within the grace period yields another pair in the
// same family and revokes nothing; after it, reuse revokes the family as before (#71).
func TestRefreshAgainWithinTheGracePeriod(t *testing.T) {
	s, _, _ := newStore(t)
	clk := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	first := issue(t, s, a.ClientID)
	second, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{})
	if err != nil || second.Repeated {
		t.Fatalf("rotation: %+v %v", second, err)
	}
	clk.Set(t0.Add(agent.RefreshGracePeriod))
	again, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{})
	if err != nil || !again.Repeated {
		t.Fatalf("within the grace period: %+v %v", again, err)
	}
	for name, p := range map[string]agent.TokenPair{"second": second, "again": again} {
		if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); err != nil {
			t.Errorf("%s access token: %v", name, err)
		}
	}
	if _, err := s.Refresh(ctx, again.RefreshToken, resource, "", agent.Holder{}); err != nil {
		t.Errorf("refresh token of the repeated pair: %v", err)
	}
	clk.Set(t0.Add(agent.RefreshGracePeriod + time.Second))
	if _, err := s.Refresh(ctx, first.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrRefreshReused) {
		t.Fatalf("after the grace period: %v", err)
	}
	if _, err := s.Authenticate(ctx, second.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("family not revoked: %v", err)
	}
}

// The grace period never helps where the token may not be rotated at all: another
// client, a revoked agent, an emergency stop, a revoked family (#71).
func TestRefreshGracePeriodExceptions(t *testing.T) {
	ctx := context.Background()
	used := func(t *testing.T) (*agent.Store, agent.Agent, agent.TokenPair) {
		s, _, _ := newStore(t)
		withClock(s)
		a := register(t, s, "A")
		p := issue(t, s, a.ClientID)
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); err != nil {
			t.Fatal(err)
		}
		return s, a, p
	}
	t.Run("another client", func(t *testing.T) {
		s, _, p := used(t)
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "https://evil.example.org/c.json", agent.Holder{}); !errors.Is(err, agent.ErrRefreshWrongClient) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("revoked agent", func(t *testing.T) {
		s, a, p := used(t)
		if err := s.Revoke(ctx, a.ClientID, admin); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("revoked family", func(t *testing.T) {
		s, _, p := used(t)
		clk := withClock(s)
		clk.Set(t0.Add(agent.RefreshGracePeriod + time.Second))
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrRefreshReused) {
			t.Fatalf("reuse: %v", err)
		}
		clk.Set(t0) // back inside the grace period: the revoked family stays revoked
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("expired token", func(t *testing.T) {
		s, _, _ := newStore(t)
		clk := withClock(s)
		a := register(t, s, "A")
		clk.Set(t0.Add(-agent.RefreshTokenTTL))
		p := issue(t, s, a.ClientID)
		clk.Set(t0.Add(-time.Second)) // used one second before it expires
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); err != nil {
			t.Fatal(err)
		}
		clk.Set(t0.Add(time.Second)) // within the grace period, but expired
		if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) || errors.Is(err, agent.ErrRefreshReused) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("other resource", func(t *testing.T) {
		s, _, p := used(t)
		if _, err := s.Refresh(ctx, p.RefreshToken, "https://other.example.org/mcp", "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) || errors.Is(err, agent.ErrRefreshReused) {
			t.Errorf("got %v", err)
		}
	})
}

func TestRefreshRejects(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	for name, token := range map[string]string{
		"empty": "", "access token": p.AccessToken, "unknown": "hmr_" + strings.Repeat("A", 43),
		"bad encoding": "hmr_" + strings.Repeat("*", 43), "wrong length": p.RefreshToken + "A",
	} {
		if _, err := s.Refresh(ctx, token, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Revoke(ctx, a.ClientID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("revoked agent: %v", err)
	}
}

func TestRevokeRevokesAccessAndRefreshTokens(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	a, other := register(t, s, "A"), register(t, s, "B")
	p, q := issue(t, s, a.ClientID), issue(t, s, other.ClientID)
	if err := s.Revoke(ctx, a.ClientID, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("access token of revoked agent: %v", err)
	}
	if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("refresh token of revoked agent: %v", err)
	}
	if _, err := s.Authenticate(ctx, q.AccessToken, resource, ""); err != nil {
		t.Errorf("other agent affected: %v", err)
	}
}

// E2E scenario 7 at unit level: emergency stop blocks all agents immediately; after
// lifting it, only newly issued tokens work.
// The stop blocks requests in the gateway, not the sign-in: tokens stay valid and rotate, so
// that the agents can say why they are refused and carry on after the release. Nothing new
// is admitted meanwhile, and an answer to an approval does not count.
func TestEmergencyStop(t *testing.T) {
	s, log, _ := newStore(t)
	ctx := context.Background()
	a, b := register(t, s, "A"), register(t, s, "B")
	pa, pb := issue(t, s, a.ClientID), issue(t, s, b.ClientID)

	if on, err := s.EmergencyStopActive(ctx); err != nil || on {
		t.Fatalf("initially active = %v, %v", on, err)
	}
	if changed, err := s.SetEmergencyStop(ctx, true, admin); err != nil || !changed {
		t.Fatalf("activate = %v, %v", changed, err)
	}
	if changed, err := s.SetEmergencyStop(ctx, true, admin); err != nil || changed {
		t.Errorf("second activation = %v, %v (want no-op)", changed, err)
	}
	if on, _ := s.EmergencyStopActive(ctx); !on {
		t.Error("not active")
	}
	if _, err := s.Authenticate(ctx, pa.AccessToken, resource, ""); err != nil {
		t.Errorf("access during stop: %v", err)
	}
	if _, err := s.StillAuthorized(ctx, pa.AccessToken, resource); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("answer during stop: %v", err)
	}
	rotated, err := s.Refresh(ctx, pb.RefreshToken, resource, "", agent.Holder{})
	if err != nil {
		t.Fatalf("refresh during stop: %v", err)
	}
	if _, err := s.IssueTokens(ctx, a.ClientID, resource); !errors.Is(err, agent.ErrEmergencyStop) {
		t.Errorf("issue during stop: %v", err)
	}

	if changed, err := s.SetEmergencyStop(ctx, false, admin); err != nil || !changed {
		t.Fatalf("release = %v, %v", changed, err)
	}
	for _, token := range []string{pa.AccessToken, rotated.AccessToken} {
		if _, err := s.Authenticate(ctx, token, resource, ""); err != nil {
			t.Errorf("token after release: %v", err)
		}
	}
	out := exported(t, log)
	if strings.Count(out, `"event":"emergency_stop.activated"`) != 1 || strings.Count(out, `"event":"emergency_stop.released"`) != 1 {
		t.Errorf("audit log:\n%s", out)
	}
	if r, err := log.Verify(ctx); err != nil || !r.Valid {
		t.Errorf("audit log = %+v, %v", r, err)
	}
}

// For who suspects a stolen token: every token goes, also when the stop was on already, and
// the release brings none back.
func TestWithdrawAllTokens(t *testing.T) {
	for name, stoppedBefore := range map[string]bool{"at once": false, "during a stop": true} {
		t.Run(name, func(t *testing.T) {
			s, log, _ := newStore(t)
			ctx := context.Background()
			a := register(t, s, "A")
			p := issue(t, s, a.ClientID)
			if stoppedBefore {
				if _, err := s.SetEmergencyStop(ctx, true, admin); err != nil {
					t.Fatal(err)
				}
			}
			if changed, err := s.WithdrawAllTokens(ctx, admin); err != nil || changed == stoppedBefore {
				t.Fatalf("withdraw = %v, %v", changed, err)
			}
			check := func(when string) {
				t.Helper()
				if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
					t.Errorf("access %s: %v", when, err)
				}
				if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
					t.Errorf("refresh %s: %v", when, err)
				}
			}
			check("during the stop")
			if _, err := s.SetEmergencyStop(ctx, false, admin); err != nil {
				t.Fatal(err)
			}
			check("after the release")
			fresh := issue(t, s, a.ClientID)
			if _, err := s.Authenticate(ctx, fresh.AccessToken, resource, ""); err != nil {
				t.Errorf("new token after release: %v", err)
			}
			out := exported(t, log)
			if strings.Count(out, `"event":"emergency_stop.activated"`) != 1 {
				t.Errorf("audit log:\n%s", out)
			}
			// audit/v1: the tokens of every agent were withdrawn with the stop, by the human
			// who withdrew them, also during a stop that was active already.
			withdrawn := `"actor":{"id":"` + admin.ID + `","kind":"user"},"credentials":{"cause":"emergency_stop","scope":"all"}`
			if strings.Count(out, withdrawn) != 1 {
				t.Errorf("credentials.withdrawn:\n%s", out)
			}
		})
	}
}

func TestWithdrawingNoTokensRecordsNothing(t *testing.T) {
	s, log, _ := newStore(t)
	if _, err := s.WithdrawAllTokens(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	if out := exported(t, log); strings.Contains(out, `"event":"credentials.withdrawn"`) {
		t.Errorf("withdrawn without tokens:\n%s", out)
	}
}

func TestEmergencyStopSetByAnotherStoreTakesEffect(t *testing.T) {
	s, log, db := newStore(t)
	ctx := context.Background()
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	cli := agent.New(db, log)
	if _, err := cli.SetEmergencyStop(ctx, true, admin); err != nil {
		t.Fatal(err)
	}
	if on, err := s.EmergencyStopActive(ctx); err != nil || !on {
		t.Errorf("active = %v, %v", on, err)
	}
	if _, err := cli.WithdrawAllTokens(ctx, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("Authenticate = %v", err)
	}
}

func TestPurgeExpiredTokens(t *testing.T) {
	s, _, db := newStore(t)
	c := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	issue(t, s, a.ClientID)
	c.Set(t0.Add(31 * 24 * time.Hour))
	keep := issue(t, s, a.ClientID)
	n, err := s.PurgeExpiredTokens(ctx, c.Now())
	if err != nil || n != 2 {
		t.Errorf("purged %d, %v; want the expired pair", n, err)
	}
	var left int
	_ = db.QueryRow(`SELECT count(*) FROM tokens`).Scan(&left)
	if left != 2 {
		t.Errorf("%d tokens left", left)
	}
	if _, err := s.Authenticate(ctx, keep.AccessToken, resource, ""); err != nil {
		t.Errorf("current token: %v", err)
	}
}

func TestTokenFunctionsReportDatabaseErrors(t *testing.T) {
	s, _, db := newStore(t)
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	db.Close()
	ctx := context.Background()
	if _, err := s.IssueTokens(ctx, a.ClientID, resource); err == nil {
		t.Error("IssueTokens succeeded")
	}
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); err == nil || errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("Authenticate = %v, want a database error", err)
	}
	if _, err := s.Refresh(ctx, p.RefreshToken, resource, "", agent.Holder{}); err == nil || errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("Refresh = %v, want a database error", err)
	}
	if _, err := s.SetEmergencyStop(ctx, true, admin); err == nil {
		t.Error("SetEmergencyStop succeeded")
	}
	if _, err := s.EmergencyStopActive(ctx); err == nil {
		t.Error("EmergencyStopActive succeeded")
	}
	if _, err := s.PurgeExpiredTokens(ctx, time.Now()); err == nil {
		t.Error("PurgeExpiredTokens succeeded")
	}
}

// A refresh token is bound to the OAuth client the agent was admitted with.
func TestRefreshChecksTheOAuthClient(t *testing.T) {
	s, _, db := newStore(t)
	ctx := context.Background()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.RegisterTx(ctx, tx, "Claude", agent.Client{ID: "https://claude.example.org/client.json", Verified: true}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, a.ClientID); got.OAuthClient != "https://claude.example.org/client.json" || !got.ClientVerified {
		t.Errorf("agent = %+v", got)
	}
	p := issue(t, s, a.ClientID)
	if _, err := s.Refresh(ctx, p.RefreshToken, resource, "https://evil.example.org/client.json", agent.Holder{}); !errors.Is(err, agent.ErrInvalidGrant) {
		t.Errorf("other client: %v", err)
	}
	if _, err := s.Refresh(ctx, p.RefreshToken, resource, "https://claude.example.org/client.json", agent.Holder{}); err != nil {
		t.Errorf("own client after a refused attempt: %v", err)
	}
}

// A used refresh token presented by another OAuth client is refused and logged, but it
// does not revoke the family: whoever replays it cannot cut the agent off.
func TestRefreshReuseByAnotherClientKeepsTheFamily(t *testing.T) {
	s, log, db := newStore(t)
	ctx := context.Background()
	const own = "https://claude.example.org/client.json"
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.RegisterTx(ctx, tx, "Claude", agent.Client{ID: own, Verified: true}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	first := issue(t, s, a.ClientID)
	second, err := s.Refresh(ctx, first.RefreshToken, resource, own, agent.Holder{})
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"used": first.RefreshToken, "unused": second.RefreshToken} {
		_, err := s.Refresh(ctx, token, resource, "https://evil.example.org/client.json", agent.Holder{})
		if !errors.Is(err, agent.ErrInvalidGrant) || errors.Is(err, agent.ErrRefreshReused) || !errors.Is(err, agent.ErrRefreshWrongClient) {
			t.Errorf("%s token from another client: %v", name, err)
		}
	}
	if _, err := s.Authenticate(ctx, second.AccessToken, resource, ""); err != nil {
		t.Errorf("family revoked by another client: %v", err)
	}
	if _, err := s.Refresh(ctx, second.RefreshToken, resource, own, agent.Holder{}); err != nil {
		t.Errorf("own client afterwards: %v", err)
	}
	out := exported(t, log)
	if strings.Count(out, `"error":"refresh_token_wrong_client"`) != 2 || strings.Contains(out, `"error":"refresh_token_reused"`) {
		t.Errorf("audit log:\n%s", out)
	}
}

func TestEmergencyStopState(t *testing.T) {
	s, _, db := newStore(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return at })
	if st, err := s.EmergencyStopState(ctx); err != nil || st.Active || !st.Since.IsZero() || st.By != "" {
		t.Errorf("initial state = %+v, %v", st, err)
	}
	if _, err := s.SetEmergencyStop(ctx, true, admin); err != nil {
		t.Fatal(err)
	}
	st, err := s.EmergencyStopState(ctx)
	if err != nil || !st.Active || !st.Since.Equal(at) || st.By != admin.ID {
		t.Errorf("on = %+v, %v", st, err)
	}
	// Switching it on again changes neither the time nor the person.
	s.SetClock(func() time.Time { return at.Add(time.Hour) })
	if _, err := s.SetEmergencyStop(ctx, true, audit.Actor{Kind: "user", ID: "other"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.EmergencyStopState(ctx); !st.Since.Equal(at) || st.By != admin.ID {
		t.Errorf("repeated on = %+v", st)
	}
	if _, err := s.SetEmergencyStop(ctx, false, admin); err != nil {
		t.Fatal(err)
	}
	if st, err := s.EmergencyStopState(ctx); err != nil || st.Active || !st.Since.IsZero() || st.By != "" {
		t.Errorf("off = %+v, %v", st, err)
	}
	_ = db.Close()
	if _, err := s.EmergencyStopState(ctx); err == nil {
		t.Error("EmergencyStopState succeeded on a closed database")
	}
}

// Issue #27: the check after a late answer to an approval request asks whether the token
// that made the request still counts: not revoked (the agent, its token family, the
// emergency stop), for the same resource; its expiry after ten minutes does not end that.
func TestStillAuthorizedIgnoresOnlyTheExpiry(t *testing.T) {
	s, _, _ := newStore(t)
	c := withClock(s)
	ctx := context.Background()
	a := register(t, s, "A")
	p := issue(t, s, a.ClientID)
	c.Set(t0.Add(time.Hour))
	if _, err := s.Authenticate(ctx, p.AccessToken, resource, ""); !errors.Is(err, agent.ErrUnauthorized) {
		t.Fatalf("expired token authenticated: %v", err)
	}
	if got, err := s.StillAuthorized(ctx, p.AccessToken, resource); err != nil || got.ClientID != a.ClientID {
		t.Errorf("StillAuthorized = %+v, %v", got, err)
	}
	for name, tc := range map[string]struct{ token, resource string }{
		"other resource": {p.AccessToken, "https://other.example.org/mcp"},
		"refresh token":  {p.RefreshToken, resource},
		"unknown":        {"hma_" + strings.Repeat("A", 43), resource},
	} {
		if _, err := s.StillAuthorized(ctx, tc.token, tc.resource); !errors.Is(err, agent.ErrUnauthorized) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Revoke(ctx, a.ClientID, audit.Actor{Kind: audit.ActorUser, ID: "u"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StillAuthorized(ctx, p.AccessToken, resource); !errors.Is(err, agent.ErrUnauthorized) {
		t.Errorf("revoked agent: %v", err)
	}
}

// Reading the emergency stop needs no write lock: a long write elsewhere delays nobody who
// has to know whether it is on.
func TestEmergencyStopIsReadDuringAWrite(t *testing.T) {
	s, _, db := newStore(t)
	if _, err := s.SetEmergencyStop(context.Background(), true, admin); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(context.Background(), nil) // IMMEDIATE: holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if on, err := s.EmergencyStopActive(ctx); err != nil || !on {
		t.Errorf("EmergencyStopActive during a write = %v, %v", on, err)
	}
}
