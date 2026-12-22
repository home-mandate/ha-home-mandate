// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
)

// The idempotency key of a direct action (decision F1 of step 0c, SPEC-v0 section 11.1
// item 12): the same key of the same agent within 24 hours returns the outcome of the
// first call and sends nothing again, as the key of an approval request does (dedup.go).
// One key names one call, whether it was asked for or executed directly: a key for
// another call is idempotency_conflict, a key of an approval request for the same call
// attaches to it or gets its outcome.
//
// The key is claimed (running) and committed before the execution. It is settled with the
// outcome if the call went to Home Assistant, or may have (executed, ha_error,
// outcome_unknown, ...); a call refused before it was sent (emergency stop, changed
// mandate, busy device, ...) releases it, so that the same key may be used again once the
// cause is gone. A process that ends in between leaves it running, and the restart sets
// it to failed/outcome_unknown (intent.Store.Recover). The check, the claim, the execution
// and the outcome run under the key's lock (lockKey), so concurrent calls with the same
// key send once.

// errIdempotencyStore is the error of a direct action refused because its idempotency key
// could not be read or stored.
const errIdempotencyStore = "idempotency_store"

// Keys ties the idempotency key of a direct action to its call and outcome (intent.Store).
type Keys interface {
	Key(ctx context.Context, clientID, key string, now time.Time) (intent.Keyed, bool, error)
	Claim(ctx context.Context, clientID, key, entityID, digest string, now time.Time) error
	Settle(ctx context.Context, clientID, key, status, code string, now time.Time) error
	Release(ctx context.Context, clientID, key string) error
}

// executeOnce executes the allowed call d once for the idempotency key of agent a.
func (g *Gateway) executeOnce(ctx context.Context, a agent.Agent, d pdp.Decision, call hass.ServiceCall, key string, gd guard) (*sdk.CallToolResult, actionOut, error) {
	digest := callDigest(d.Resource.Category, d.Action, call)
	if digest == "" {
		// Fail closed: without a fingerprint the key cannot tell calls apart.
		g.cfg.Logger.Error("call fingerprint failed, action refused", "entity_id", d.Resource.EntityID)
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: errFingerprint})
		return nil, actionOut{}, errors.New(codeFailed)
	}
	unlock, err := g.lockKey(ctx, a.ClientID, key)
	if err != nil {
		// The agent gave up while another call with its key was under way.
		_ = g.record(ctx, a, d, true, abandoned())
		return nil, actionOut{}, errors.New(codeFailed)
	}
	r, err := g.keyRepeat(ctx, a.ClientID, d.Resource.EntityID, digest, key)
	if err == nil && r == nil {
		err = g.claimKey(ctx, a.ClientID, key, d.Resource.EntityID, digest)
	}
	if err != nil {
		unlock()
		return nil, actionOut{}, g.keyFailed(ctx, a, d, err)
	}
	if r != nil {
		// Attaching to an open approval request waits for it: not under the lock.
		unlock()
		return g.answerRepeat(ctx, a, d, r)
	}
	defer unlock()
	done := g.dispatch(ctx, a, d, call, approvalRef{}, gd)
	g.settleKey(ctx, a.ClientID, key, d.Resource.EntityID, done)
	return done.res, done.out, done.err
}

// claimKey claims key for the call, bounded by journalTimeout and not ended with the
// agent's request: a claim that commits as the agent gives up must not come back as the
// context's error, which would leave the key running without its call, and repeats
// answered outcome_unknown until the next start although nothing was sent. A request
// given up goes on as such (dispatch), and the key is settled or released.
func (g *Gateway) claimKey(ctx context.Context, clientID, key, entityID, digest string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalTimeout)
	defer cancel()
	return g.cfg.Keys.Claim(ctx, clientID, key, entityID, digest, g.cfg.Now())
}

// keyFailed records a request whose idempotency key could not be read or claimed, direct
// or to a human (whose repeats are also looked up in the approval journal), and returns
// the agent's answer: a request the agent gave up meanwhile as such (abandoned), a fault
// of the approval journal (journal_unavailable) or of the key store (idempotency_store)
// as unavailable. A context error with the agent's context still open is the store's own
// bound (claimKey's journalTimeout), a fault of the store, not a request given up.
func (g *Gateway) keyFailed(ctx context.Context, a agent.Agent, d pdp.Decision, err error) error {
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		_ = g.record(ctx, a, d, true, abandoned())
		return errors.New(codeFailed)
	}
	cause := errIdempotencyStore
	if errors.Is(err, approval.ErrJournal) {
		cause = errJournal
	}
	g.cfg.Logger.Error("idempotency key or approval journal unreadable, or key not stored; request refused", "error", err)
	_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: cause})
	return errors.New(codeUnavailable)
}

// settleKey stores the outcome of the execution done under key: settled if the call went
// out, released if nothing was sent. A key that cannot be released is settled instead, as
// what the agent was told; one whose outcome cannot be stored stays running, and a repeat
// is answered outcome_unknown, nothing is sent again. The writes hold the key's lock, so
// they are bounded by journalTimeout.
func (g *Gateway) settleKey(ctx context.Context, clientID, key, entityID string, done dispatched) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalTimeout)
	defer cancel()
	if !done.sent {
		err := g.cfg.Keys.Release(ctx, clientID, key)
		if err == nil {
			return
		}
		g.cfg.Logger.Error("idempotency key of a call that sent nothing not released; it keeps the refusal", "entity_id", entityID, "error", err)
	}
	status, code := outcomeOf(done.err)
	err := g.cfg.Keys.Settle(ctx, clientID, key, status, code, g.cfg.Now())
	switch {
	case errors.Is(err, intent.ErrKeyNotRunning):
		// Removed with its agent, or expired, while the call ran.
		g.cfg.Logger.Warn("outcome of an idempotency key not stored: the idempotency key no longer running", "entity_id", entityID)
	case err != nil:
		g.cfg.Logger.Error("outcome of an idempotency key not stored", "entity_id", entityID, "error", err)
	}
}

// outcomeOf is the status and code of a key from what execute answered the agent.
func outcomeOf(err error) (status, code string) {
	if err == nil {
		return intent.KeyExecuted, ""
	}
	head, tail, _ := strings.Cut(err.Error(), ": ")
	switch head {
	case codeFailed, codeDenied, codeUnavailable:
		return head, tail
	}
	return intent.KeyFailed, err.Error()
}

// directEarlier answers a call whose idempotency key names a direct execution, marked as
// earlier: an execution as already_executed with its time, any other outcome with
// "earlier result of" in the text; one still running, whose outcome was never stored,
// as outcome_unknown. Never a plain executed: nothing was sent again.
func directEarlier(d pdp.Decision, k intent.Keyed) (*sdk.CallToolResult, actionOut, error) {
	when := k.At.UTC().Format(time.RFC3339)
	if k.Status == intent.KeyExecuted {
		text := fmt.Sprintf("ALREADY EXECUTED: %s on %s was executed at %s with this idempotency_key; it was NOT executed "+
			"again now. Use another key if it really should happen a second time.", d.Action, d.Resource.EntityID, when)
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, actionOut{Status: statusAlreadyExecuted}, nil
	}
	answer := k.Status
	switch {
	case k.Status == intent.KeyRunning:
		answer = codeFailed + ": " + intent.ErrorOutcomeUnknown
	case k.Error != "":
		answer += ": " + k.Error
	}
	return nil, actionOut{}, fmt.Errorf("%s (earlier result of %s; nothing was sent again)", answer, when)
}
