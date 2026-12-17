// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"time"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/ha"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
)

// Right before a command goes to Home Assistant (execute), direct or confirmed:
//
//  1. It waits for its turn on the device (deviceTurn): one command per device at a time,
//     so that two agents, or two confirmations, acting on one device almost at once are
//     sent one after the other, and the second is checked against what the first did.
//  2. With its turn, everything that may have changed since the decision is checked again
//     (recheck): the emergency stop, the token, availability, the clock, the mandate, the
//     validity of a confirmation, the unit of a confirmed temperature and the state that
//     was shown with it.
//
// Both hold no database write: the checks only read, and the turn is held in memory.

const (
	// errMandateUnavailable is the error of a request whose mandate could not be loaded
	// again before it was executed.
	errMandateUnavailable = "mandate_unavailable"
	// errTokenUnchecked is the error of a request whose token could not be checked again
	// before it was executed: the store failed, which is no revocation.
	errTokenUnchecked = "token_unchecked"
	// errDeviceBusy is the error of a command that got no turn on its device: another
	// command held it too long, or the agent already had a command waiting for it. Nothing
	// was sent.
	errDeviceBusy = "device_busy"
	// recheckLimit bounds the reads of the checks right before the call (recheck), which
	// hold the device's turn: a database that hangs refuses the command instead.
	recheckLimit = 5 * time.Second
)

// recheckTimeout is recheckLimit, a variable for tests.
var recheckTimeout = recheckLimit

// recheck checks again what may have changed between the decision and the call; the
// command may be sent if it returns a nil error. Otherwise the result is what to record,
// with the codes of the checks after a confirmation (afterApproval), and the error is the
// agent's answer. A request the agent gave up is checked all the same: only the call ends
// with it. The reads are bounded by recheckTimeout.
func (g *Gateway) recheck(ctx context.Context, a agent.Agent, d pdp.Decision, call ha.ServiceCall, gd guard) (audit.Result, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckTimeout)
	defer cancel()
	stop := func() (audit.Result, error) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}, errors.New(codeDenied + ": emergency_stop")
	}
	if g.stopped(ctx) {
		return stop()
	}
	// The token may have expired meanwhile; what counts is that nothing revoked it. The
	// check refuses during an emergency stop too: a stop pressed just now is named as such.
	if _, err := g.cfg.Agents.StillAuthorized(ctx, gd.token, g.cfg.Resource); err != nil {
		if g.stopped(ctx) {
			return stop()
		}
		if !errors.Is(err, agent.ErrUnauthorized) {
			g.cfg.Logger.Error("token check right before the call failed", "error", err)
			return audit.Result{Status: audit.StatusFailed, Error: errTokenUnchecked}, errors.New(codeUnavailable)
		}
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAuthentication}, errors.New(codeDenied + ": unauthorized")
	}
	if code := g.unavailable(); code != "" {
		return audit.Result{Status: audit.StatusFailed, Error: code}, errors.New(codeUnavailable)
	}
	if g.clockWrong(ctx) {
		return audit.Result{Status: audit.StatusFailed, Error: errClockBehind}, errors.New(codeUnavailable)
	}
	snap, err := g.cfg.PDP.Snapshot(ctx, a.ClientID)
	if err != nil {
		g.cfg.Logger.Error("loading the mandate right before the call failed", "error", err)
		return audit.Result{Status: audit.StatusFailed, Error: errMandateUnavailable}, errors.New(codeUnavailable)
	}
	t := g.lookUp(d.Resource.EntityID)
	// A confirmed device removed or renamed while the command waited is gone, as after the
	// confirmation (afterApproval); the directory is current here (checked above).
	if gd.confirmed() && !t.known {
		return audit.Result{Status: audit.StatusFailed, Error: codeNotFound}, errors.New(codeFailed + ": " + codeNotFound)
	}
	// A direct command is decided again; it goes out only as it was decided, so a device
	// that changed its category (or became critical) is refused, never sent on a decision
	// for what it was.
	if now := t.decide(snap, d.Action, d.Parameters); !stillExecutable(d.Result, now.Result, gd.confirmed()) ||
		!gd.confirmed() && t.known && stale(d, t.dev) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}, errors.New(codeDenied + ": mandate_changed")
	}
	if gd.confirmed() && stale(d, t.dev) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval, Error: errApprovalStale}, staleAnswer(gd.canRead)
	}
	if gd.confirmed() && !g.cfg.Now().Before(gd.expires) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, errors.New(codeDenied + ": approval_expired")
	}
	// The household's unit may have changed while the confirmed command waited.
	if gd.confirmed() {
		if result, refusal := g.unitChanged(d); refusal != nil {
			return result, refusal
		}
	}
	// The state that was shown (SPEC-v0 section 11.1 item 10, state.go), as it is now that
	// no other command on the device is under way.
	if code := stateCheck(d.Resource.Category, d.Action, call, gd.state, t.dev, t.known); code != "" {
		return audit.Result{Status: audit.StatusFailed, Error: code}, errors.New(codeFailed + ": " + agentCode(code, gd.canRead))
	}
	return audit.Result{}, nil
}

// stillExecutable tells whether the evaluation right before the call still lets a request
// decided as decided run: a confirmed one as after its confirmation
// (executableAfterConfirmation), a direct one only on the same mandate version and still
// as an allow.
func stillExecutable(decided, now evaluator.Result, confirmed bool) bool {
	if confirmed {
		return executableAfterConfirmation(decided, now)
	}
	return now.MandateDigest == decided.MandateDigest && effective(now) == evaluator.Allow
}

// confirmed tells whether the guard is that of a confirmed request.
func (gd guard) confirmed() bool {
	return !gd.expires.IsZero()
}

// deviceTurn waits until no other command on entityID is being checked or sent, while
// ctx lasts and at most CallTimeout, and returns what ends the turn (once, however often it
// is called). The turn is per device, whichever agent asks; the emergency stop never waits
// for it. An agent waits with one command per device at a time: while one waits, another
// of the same agent gets errAlreadyWaiting at once, so that no agent keeps a device's turn
// with a queue of slow commands.
func (g *Gateway) deviceTurn(ctx context.Context, clientID, entityID string) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	defer cancel()
	return g.gates.lock(wait, entityID, clientID)
}

// noTurn records a command that got no turn on its device, sent nothing, and returns the
// agent's answer: for an agent that gave up, as a call it gave up (abandoned); otherwise
// failed/device_busy, also to the agent, which may try again shortly. A confirmed command
// of an agent that may not read the device answers the generic not_executed (agentCode),
// as the state checks do; a direct one keeps device_busy, as every refusal after the
// decision does: its mandate allowed the agent the action itself. The entry is kept if the
// log cannot take it now (denyOrKeep).
func (g *Gateway) noTurn(ctx context.Context, a agent.Agent, d pdp.Decision, appr approvalRef, gd guard, err error) error {
	g.cfg.Logger.Warn("no turn on the device, action not executed", "entity_id", d.Resource.EntityID, "error", err)
	if ctx.Err() != nil {
		g.denyOrKeep(ctx, a, d, appr, abandoned(ctx.Err()))
		return errors.New(codeFailed)
	}
	g.denyOrKeep(ctx, a, d, appr, audit.Result{Status: audit.StatusFailed, Error: errDeviceBusy})
	return errors.New(codeFailed + ": " + agentCode(errDeviceBusy, gd.canRead || !gd.confirmed()))
}

// abandoned is the result of a request its agent gave up (err, the end of its context)
// before anything was sent: failed as a call to Home Assistant it gave up (callFailure),
// never a denial.
func abandoned(err error) audit.Result {
	return audit.Result{Status: audit.StatusFailed, Error: callFailure(err)}
}

// staleAnswer is the agent's answer to a confirmation that no longer describes the device
// (approval_stale): an agent that may not read the device gets the generic answer of the
// state checks (agentCode), as it may learn nothing about the device.
func staleAnswer(canRead bool) error {
	if !canRead {
		return errors.New(codeFailed + ": " + errNotExecuted)
	}
	return errors.New(codeDenied + ": " + errApprovalStale)
}
