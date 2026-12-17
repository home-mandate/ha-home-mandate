// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"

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
//     validity of a confirmation and the state that was shown with it.
//
// Both hold no database write: the checks only read, and the turn is held in memory.

// errMandateUnavailable is the error of a request whose mandate could not be loaded again
// before it was executed.
const errMandateUnavailable = "mandate_unavailable"

// recheck checks again what may have changed between the decision and the call; the
// command may be sent if it returns a nil error. Otherwise the result is what to record,
// with the codes of the checks after a confirmation (afterApproval), and the error is the
// agent's answer. A request the agent gave up is checked all the same: only the call ends
// with it.
func (g *Gateway) recheck(ctx context.Context, a agent.Agent, d pdp.Decision, call ha.ServiceCall, gd guard) (audit.Result, error) {
	ctx = context.WithoutCancel(ctx)
	stop := func() (audit.Result, error) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}, errors.New(codeDenied + ": emergency_stop")
	}
	if g.stopped(ctx) {
		return stop()
	}
	// The token may have expired meanwhile; what counts is that nothing revoked it. The
	// check refuses during an emergency stop too: a stop pressed just now is named as such.
	if _, err := g.cfg.Agents.StillAuthorized(ctx, gd.token, g.cfg.Resource); err != nil {
		if !errors.Is(err, agent.ErrUnauthorized) {
			g.cfg.Logger.Error("token check right before the call failed", "error", err)
		}
		if g.stopped(ctx) {
			return stop()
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
	if now := t.decide(snap, d.Action, d.Parameters); !stillExecutable(d.Result, now.Result, gd.confirmed()) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}, errors.New(codeDenied + ": mandate_changed")
	}
	if gd.confirmed() && !g.cfg.Now().Before(gd.expires) {
		return audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, errors.New(codeDenied + ": approval_expired")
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

// deviceGate gives the turn on one device to one command at a time.
type deviceGate struct {
	turn chan struct{} // capacity 1: full while a command holds the turn
	// users are the commands holding or waiting for the turn; the gate is dropped when
	// none is left, so the gates are bounded by the requests under way. Guarded by
	// Gateway.gatesMu.
	users int
}

// deviceTurn waits until no other command on entityID is being checked or sent, while
// ctx lasts and at most CallTimeout, and returns what ends the turn. The turn is per
// device, whichever agent asks; the emergency stop never waits for it.
func (g *Gateway) deviceTurn(ctx context.Context, entityID string) (func(), error) {
	g.gatesMu.Lock()
	if g.gates == nil {
		g.gates = map[string]*deviceGate{}
	}
	gate := g.gates[entityID]
	if gate == nil {
		gate = &deviceGate{turn: make(chan struct{}, 1)}
		g.gates[entityID] = gate
	}
	gate.users++
	g.gatesMu.Unlock()
	leave := func() {
		g.gatesMu.Lock()
		defer g.gatesMu.Unlock()
		if gate.users--; gate.users == 0 {
			delete(g.gates, entityID)
		}
	}
	wait, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
	defer cancel()
	select {
	case gate.turn <- struct{}{}:
		return func() {
			<-gate.turn
			leave()
		}, nil
	case <-wait.Done():
		leave()
		return nil, wait.Err()
	}
}
