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
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/ha"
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
// The key is claimed (running) and committed before the execution and settled with its
// outcome afterwards; a process that ends in between leaves it running, and the restart
// sets it to failed/outcome_unknown (intent.Store.Recover). The check, the claim, the
// execution and the outcome run under the key's lock, so concurrent calls with the same
// key send once.

// Keys ties the idempotency key of a direct action to its call and outcome (intent.Store).
type Keys interface {
	Key(ctx context.Context, clientID, key string, now time.Time) (intent.Keyed, bool, error)
	Claim(ctx context.Context, clientID, key, entityID, digest string, now time.Time) error
	Settle(ctx context.Context, clientID, key, status, code string, now time.Time) error
}

// executeOnce executes the allowed call d once for the idempotency key of agent a.
func (g *Gateway) executeOnce(ctx context.Context, a agent.Agent, d pdp.Decision, call ha.ServiceCall, key string, gd guard) (*sdk.CallToolResult, actionOut, error) {
	digest := callDigest(d.Resource.Category, d.Action, call)
	if digest == "" {
		// Fail closed: without a fingerprint the key cannot tell calls apart.
		g.cfg.Logger.Error("call fingerprint failed, action refused", "entity_id", d.Resource.EntityID)
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: errFingerprint})
		return nil, actionOut{}, errors.New(codeFailed)
	}
	lock := g.keyLock(a.ClientID + "\x00" + key)
	lock.Lock()
	r, err := g.keyRepeat(ctx, a.ClientID, d.Resource.EntityID, digest, key)
	if err == nil && r == nil {
		err = g.cfg.Keys.Claim(ctx, a.ClientID, key, d.Resource.EntityID, digest, g.cfg.Now())
	}
	if err != nil {
		lock.Unlock()
		g.cfg.Logger.Error("idempotency key unreadable or not stored, action refused", "error", err)
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: errJournal})
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	if r != nil {
		// Attaching to an open approval request waits for it: not under the lock.
		lock.Unlock()
		return g.answerRepeat(ctx, a, d, r)
	}
	defer lock.Unlock()
	res, out, err := g.execute(ctx, a, d, call, approvalRef{}, gd)
	status, code := outcomeOf(err)
	if serr := g.cfg.Keys.Settle(context.WithoutCancel(ctx), a.ClientID, key, status, code, g.cfg.Now()); serr != nil {
		// The key stays running: a repeat is answered outcome_unknown, nothing is sent again.
		g.cfg.Logger.Error("outcome of an idempotency key not stored", "entity_id", d.Resource.EntityID, "error", serr)
	}
	return res, out, err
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
