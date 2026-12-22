// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/spec/evaluator"
	"github.com/home-mandate/spec/jcs"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
)

// errAsk tells performAction that a human must confirm; it never reaches the agent.
var errAsk = errors.New("ask")

const (
	// maxReasonRunes bounds the reason an agent may give; the human sees at most 200.
	maxReasonRunes = 1000
	// maxPendingAsks bounds the approval requests one agent may have waiting, against
	// flooding the approvers and holding many requests open.
	maxPendingAsks = 2
)

// askHuman asks the approvers of the mandate and executes only after a valid
// confirmation. Every outcome is in the audit log with the approval. An agent whose last
// request for the device was not approved waits before anyone is asked again. The
// request outlives the call: it is followed in the background (follow), and the call
// waits for its outcome at most ApprovalWait (await).
func (g *Gateway) askHuman(ctx context.Context, a agent.Agent, token string, d pdp.Decision, call hass.ServiceCall, reason, key string) (*sdk.CallToolResult, actionOut, error) {
	digest := callDigest(d.Resource.Category, d.Action, call)
	if digest == "" {
		// Fail closed: without a fingerprint repeats cannot be told apart.
		g.cfg.Logger.Error("call fingerprint failed, request refused", "entity_id", d.Resource.EntityID)
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: errFingerprint})
		return nil, actionOut{}, errors.New(codeFailed)
	}
	// The key first, then the device: the same key for two devices at once is checked and
	// registered by one call at a time (always in this order, so no deadlock).
	unlockKey := func() {}
	if key != "" {
		var err error
		if unlockKey, err = g.lockKey(ctx, a.ClientID, key); err != nil {
			// The agent gave up while another call with its key was under way.
			_ = g.record(ctx, a, d, true, abandoned())
			return nil, actionOut{}, errors.New(codeFailed)
		}
	}
	deviceLock := g.deviceLock(deviceKey(a.ClientID, d.Resource.EntityID))
	deviceLock.Lock()
	unlock := func() {
		deviceLock.Unlock()
		unlockKey()
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	// A repeated call asks nobody: it attaches to the open request, gets the result of
	// one executed a short while ago, or is refused (dedup.go). That reads the journal and
	// the idempotency keys of direct actions: a request the agent gave up meanwhile, a
	// fault of the journal and one of the key store are told apart as for a direct action
	// (keyFailed).
	r, err := g.findRepeat(ctx, a.ClientID, d.Resource.EntityID, d.Action, call, digest, key)
	if err != nil {
		return nil, actionOut{}, g.keyFailed(ctx, a, d, err)
	}
	if r != nil {
		unlock()
		locked = false
		return g.answerRepeat(ctx, a, d, r)
	}
	// Nobody is asked for what is done already (SPEC-v0 section 11.1 item 10, state.go),
	// unless the agent may not read the device: then it must not learn its state, and the
	// human, who sees it, is asked.
	canRead := g.mayRead(ctx, a.ClientID, d.Resource.EntityID)
	if dev := g.knownState(d.Resource.EntityID); canRead && dev != nil && !repeatable(d.Resource.Category) && reachedNow(d.Resource.Category, d.Action, call, *dev) {
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: errAlreadyInState})
		return nil, actionOut{}, errors.New(codeFailed + ": " + errAlreadyInState)
	}
	if left := g.cooling(a.ClientID, d.Resource.EntityID); left > 0 {
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval, Error: "approval_cooldown"})
		return g.retryLater("approval_cooldown", "for this device", "", g.cfg.Now().Add(left))
	}
	// A request counts until it ends, not until this call returns (SPEC-v0 section 11.1
	// item 7): follow releases it.
	if !g.reserve(a.ClientID) {
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval})
		why := fmt.Sprintf("You have %d requests waiting for a human; approval_status gives their outcome", maxPendingAsks)
		if at := g.firstEnd(a.ClientID); !at.IsZero() {
			return g.retryLater("approval_pending", "", why, at)
		}
		return nil, actionOut{}, errors.New(codeDenied + ": approval_pending: " + why)
	}

	ref := newAgentRef()
	req := approval.Request{ClientID: a.ClientID, Agent: a.DisplayName, EntityID: d.Resource.EntityID, Area: catalog.Room(d.Resource.Areas),
		Device: d.Resource.EntityID, Action: d.Action, Reason: reason, Params: shownParams(d, call), Critical: criticalRequest(d),
		Record: &approval.Record{Entry: g.entry(a, d, true, audit.Result{}), ParamsDigest: digest, AgentRef: ref, IdempotencyKey: key}}
	if dev, ok := g.cfg.Catalog.Lookup(d.Resource.EntityID); ok {
		if name, _ := dev.Attributes["friendly_name"].(string); name != "" {
			req.Device = name
		}
		// A read neither shows the state nor keeps it in the journal: it is what the
		// human is asked to give away (issue #46).
		if d.Action != "read" {
			req.State = shownState(dev.Category, dev.State)
		}
	}
	if ap := d.Result.Approval; ap != nil {
		req.Approvers, req.Timeout = ap.Approvers, ap.Duration()
	}
	// Only the approvers learn that the mandate in audit mode would deny, and by which rule
	// (SPEC-v0 section 11.1 item 2, decision E3); the agent never does.
	if d.Result.NotEnforced && d.Result.Confirm {
		req.WouldDenyRule = d.Result.RuleID
	}
	w := &waiting{ref: ref, clientID: a.ClientID, entityID: d.Resource.EntityID, action: d.Action, digest: digest, key: key,
		state: req.State, canRead: canRead, started: make(chan struct{}), answered: make(chan struct{}), done: make(chan struct{})}
	// Registered before the device lock is let go: a repeat from now on attaches to it.
	g.register(w)
	g.track(w)
	unlock()
	locked = false
	// Calls may attach to the request from now on: it must not fail because this one ends.
	p, err := g.cfg.Approvals.Start(context.WithoutCancel(ctx), req)
	if err != nil {
		res, out, err := g.notStarted(ctx, a, d, p.ID, err)
		g.finish(w, out, err)
		return res, out, err
	}
	g.started(w, p)
	go g.follow(w, p, a, token, d, call, req.Timeout)
	return g.await(ctx, w)
}

// notStarted records a request that could not be made (SPEC-v0 section 9.1: no approval,
// and no request in the UI to close); one that is in the journal but reached nobody
// ends there (row).
func (g *Gateway) notStarted(ctx context.Context, a agent.Agent, d pdp.Decision, row string, err error) (*sdk.CallToolResult, actionOut, error) {
	ref := approvalRef{row: row}
	if errors.Is(err, approval.ErrJournal) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: errJournal}, ref)
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	if !errors.Is(err, approval.ErrNoApprover) {
		g.cfg.Logger.Error("approval request failed", "error", err)
	}
	_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, ref)
	return nil, actionOut{}, errors.New(codeDenied + ": no_approver")
}

// settle records how a request ended and, after a confirmation, checks again and
// executes. It runs in the background (follow) with a context of its own.
func (g *Gateway) settle(ctx context.Context, a agent.Agent, token string, d pdp.Decision, call hass.ServiceCall, res approval.Result, timeout time.Duration, state string, canRead bool) (*sdk.CallToolResult, actionOut, error) {
	appr := approvalRef{approval: &audit.Approval{Outcome: res.Outcome, By: res.By, Via: res.Via, At: res.At, Cause: res.Cause},
		id: res.ID, row: res.ID}
	if res.Outcome == approval.OutcomeCancelled {
		// Withdrawing and asking again would notify the approvers again and again: a
		// withdrawal starts the same wait as a refusal. An end by the emergency stop, a
		// revocation or a restart is none of the agent's doing.
		if res.Cause == audit.CauseWithdrawn {
			g.coolDown(a.ClientID, d.Resource.EntityID)
		}
		return g.cancelled(ctx, a, token, d, appr)
	}
	if res.Outcome == approval.OutcomeApproved {
		g.forgive(a.ClientID, d.Resource.EntityID)
		return g.afterApproval(ctx, a, token, d, call, appr, res.At.Add(g.approvalValidity(timeout)), state, canRead)
	}
	var code string
	switch res.Outcome {
	case approval.OutcomeRejected:
		code = "approval_rejected"
		g.coolDown(a.ClientID, d.Resource.EntityID)
	case approval.OutcomeInvalidResponse:
		code = "approval_invalid"
		g.coolDown(a.ClientID, d.Resource.EntityID)
	default:
		code = "approval_timeout"
		g.coolDownAfterTimeout(a.ClientID, d.Resource.EntityID)
	}
	_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, appr)
	return nil, actionOut{}, errors.New(codeDenied + ": " + code)
}

// shownParams is what the human sees of the call besides device and action: its service
// data, and for arming the alarm the mode, which is part of the service, not of the data.
// A temperature carries its unit, so that 70 is not taken for degrees Celsius.
func shownParams(d pdp.Decision, call hass.ServiceCall) map[string]any {
	if d.Resource.Category == "alarm" && d.Action == "arm" {
		return map[string]any{"mode": strings.TrimPrefix(call.Service, vocabulary["alarm"]["arm"].service)}
	}
	unit := unitOf(d.Parameters)
	if unit == "" {
		return call.Data
	}
	data := maps.Clone(call.Data)
	for name := range temperatureCallParams() {
		if t, ok := data[name]; ok {
			data[name] = fmt.Sprintf("%v %s", t, unit)
		}
	}
	return data
}

// approvalRef is the outcome of an approval request for its audit entry: the approval
// (nil when no request was made), the request's ID, which tells the UI which open
// request the entry closes, and the request in the journal that the entry ends (the same
// ID; also set when the request reached nobody, which the UI never showed).
type approvalRef struct {
	approval *audit.Approval
	id       string
	row      string
	// intent is the ID of a direct execution in the intent store (SPEC-v0 section 9);
	// empty for a confirmed request, whose journal row is its intent.
	intent string
}

// cancelled records a request that ended before anyone answered (SPEC-v0 section 11.1
// item 8, decision F1) as cancelled with its cause and the denied_by that matches it: a
// revocation of the agent (its token no longer counts) denies by authentication, one of
// only its mandate by mandate.
func (g *Gateway) cancelled(ctx context.Context, a agent.Agent, token string, d pdp.Decision, appr approvalRef) (*sdk.CallToolResult, actionOut, error) {
	deniedBy := audit.DeniedByApproval
	switch appr.approval.Cause {
	case audit.CauseEmergencyStop:
		deniedBy = audit.DeniedByEmergencyStop
	case audit.CauseRevoked:
		deniedBy = audit.DeniedByMandate
		if _, err := g.cfg.Agents.StillAuthorized(ctx, token, g.cfg.Resource); err != nil {
			if !errors.Is(err, agent.ErrUnauthorized) {
				g.cfg.Logger.Error("token check after a revocation failed", "error", err)
			}
			deniedBy = audit.DeniedByAuthentication
		}
	}
	_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: deniedBy}, appr)
	return nil, actionOut{}, errors.New(codeDenied + ": " + cancelledCode(appr.approval.Cause, deniedBy))
}

// callDigest is the digest of the effective call: domain, service and data as they would
// be executed, canonicalised (RFC 8785), so that 50 and 50.0 or another key order are the
// same call. A number of a declared parameter counts in whole steps of the vocabulary's
// unit, as everywhere in the specification (SPEC-v0 section 4.5): 21.5 degrees is 2150, a
// volume level of 0.4 is 40 (issue #108). So the canonical form holds integers only. It is
// empty if a number is no whole step or the call cannot be encoded, which never happens
// for a call that buildCall made.
func callDigest(category, action string, call hass.ServiceCall) string {
	params := vocabulary[category][action].params
	stepped := make(map[string]any, len(call.Data))
	for name, value := range call.Data {
		p, declared := params[name]
		if !declared || (p.kind != "int" && p.kind != "number") {
			stepped[name] = value
			continue
		}
		n, ok := exactSteps(value, int64(max(p.steps, 1)))
		if !ok {
			return ""
		}
		stepped[name] = n
	}
	data, err := json.Marshal(map[string]any{"domain": call.Domain, "service": call.Service, "entity_id": call.EntityID, "data": stepped})
	if err != nil {
		return ""
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return ""
	}
	canonical, err := jcs.Canonicalize(generic)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// afterApproval checks again what may have changed while the human decided: the
// emergency stop, the agent's token (revoked, e.g. after refresh token reuse), the device
// (removed or renamed), the mandate (a revoked agent's mandate denies), whether the request
// still describes the device (stale) and the availability.
//
// A confirmation is valid until expires, its timeout after it was given (SPEC-v0 section
// 11.1 item 5): it is checked right before the call, and the call to Home Assistant ends
// at that point at the latest.
func (g *Gateway) afterApproval(ctx context.Context, a agent.Agent, token string, d pdp.Decision, call hass.ServiceCall, appr approvalRef, expires time.Time, state string, canRead bool) (*sdk.CallToolResult, actionOut, error) {
	if g.stopped(ctx) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}, appr)
		return nil, actionOut{}, errors.New(codeDenied + ": emergency_stop")
	}
	// The token that made the request may have expired meanwhile (10 minutes); what counts
	// is that nothing revoked it (agent.Store.StillAuthorized).
	if _, err := g.cfg.Agents.StillAuthorized(ctx, token, g.cfg.Resource); err != nil {
		if !errors.Is(err, agent.ErrUnauthorized) {
			// A store that cannot be read is no revocation (as in recheck).
			g.cfg.Logger.Error("token check after an approval failed", "error", err)
			_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: errTokenUnchecked}, appr)
			return nil, actionOut{}, errors.New(codeUnavailable)
		}
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAuthentication}, appr)
		return nil, actionOut{}, errors.New(codeDenied + ": unauthorized")
	}
	// A device removed or renamed meanwhile is gone, not a changed mandate; while the
	// directory is not current it may only seem gone.
	dev, exists := g.cfg.Catalog.Lookup(d.Resource.EntityID)
	if !exists {
		code := cmp.Or(g.unavailable(), codeNotFound)
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: code}, appr)
		if code != codeNotFound {
			return nil, actionOut{}, errors.New(codeUnavailable)
		}
		return nil, actionOut{}, errors.New(codeFailed + ": " + codeNotFound)
	}
	snap, err := g.cfg.PDP.Snapshot(ctx, a.ClientID)
	if err != nil {
		g.cfg.Logger.Error("loading the mandate after an approval failed", "error", err)
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: "mandate_unavailable"}, appr)
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	if now := snap.Decide(d.Resource.EntityID, d.Action, d.Parameters); !executableAfterConfirmation(d.Result, now.Result) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}, appr)
		return nil, actionOut{}, errors.New(codeDenied + ": mandate_changed")
	}
	if stale(d, dev) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval, Error: errApprovalStale}, appr)
		return nil, actionOut{}, staleAnswer(canRead)
	}
	if code := g.unavailable(); code != "" {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: code}, appr)
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	if g.clockWrong(ctx) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: errClockBehind}, appr)
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	if !g.cfg.Now().Before(expires) {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, appr)
		return nil, actionOut{}, errors.New(codeDenied + ": approval_expired")
	}
	// The household's unit may have changed while the human decided.
	if result, refusal := g.unitChanged(d); refusal != nil {
		_ = g.recordApproval(ctx, a, d, result, appr)
		return nil, actionOut{}, refusal
	}
	// The state that was shown (SPEC-v0 section 11.1 item 10, state.go); Home Assistant
	// is connected and the directory current here (checked above).
	dev, exists = g.cfg.Catalog.Lookup(d.Resource.EntityID)
	if code := stateCheck(d.Resource.Category, d.Action, call, state, dev, exists); code != "" {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: code}, appr)
		return nil, actionOut{}, errors.New(codeFailed + ": " + agentCode(code, canRead))
	}
	if d.Action == "read" {
		return g.readConfirmed(ctx, a, d, appr)
	}
	return g.execute(ctx, a, d, call, appr, guard{token: token, expires: expires, state: state, canRead: canRead})
}

// unitChanged refuses a temperature confirmed in another unit than the household's now: it
// is never executed in another unit (failed/temperature_unit_changed, unavailable to the
// agent). Checked after the confirmation (afterApproval) and again right before the call
// (recheck). A nil error: no temperature, or the same unit.
func (g *Gateway) unitChanged(d pdp.Decision) (audit.Result, error) {
	if unit := unitOf(d.Parameters); unit != "" && unit != g.temperatureUnit() {
		return audit.Result{Status: audit.StatusFailed, Error: errTemperatureUnitChanged}, errors.New(codeUnavailable)
	}
	return audit.Result{}, nil
}

// errApprovalStale is the error of a confirmation of a request that no longer describes
// the device: it went out as non-critical and the device is critical now, or the device's
// category changed (a cover that became a gate). What the approvers confirmed, and who was
// asked, is not what would be executed; asked again, the request goes out as the device is
// now.
const errApprovalStale = "approval_stale"

// stale tells whether the confirmed request d no longer describes the device dev as it is
// now: its category changed, or the request was not critical and would be now. A device
// that became less critical (mark removed) is not stale: more was asked than needed.
func stale(d pdp.Decision, dev catalog.Device) bool {
	if dev.Category != d.Resource.Category {
		return true
	}
	now := d
	now.Resource.Critical = dev.Critical
	return !criticalRequest(d) && criticalRequest(now)
}

// executableAfterConfirmation tells whether a confirmed request may be executed after the
// evaluation before the execution (SPEC-v0 section 11.1 item 6, decision E2): only on the
// mandate version that was confirmed, and for a confirmed ask only if the result is no
// deny at all, also none that audit mode does not enforce. A confirmed deny that required
// a confirmation (confirm: true) runs on allow, ask or again such a deny; any other deny
// stops it. Both are then recorded with the evaluation that was confirmed.
func executableAfterConfirmation(confirmed, now evaluator.Result) bool {
	if now.MandateDigest != confirmed.MandateDigest {
		return false
	}
	if now.Decision != evaluator.Deny {
		return true
	}
	return confirmed.Decision == evaluator.Deny && confirmed.NotEnforced && confirmed.Confirm && now.NotEnforced && now.Confirm
}

// readConfirmed reads the device after a confirmation (issue #46): the state goes to the
// agent only if the read is in the audit log, and it is never stored elsewhere (the
// journal keeps only that it was read).
func (g *Gateway) readConfirmed(ctx context.Context, a agent.Agent, d pdp.Decision, appr approvalRef) (*sdk.CallToolResult, actionOut, error) {
	dev, ok := g.cfg.Catalog.Lookup(d.Resource.EntityID)
	if !ok {
		_ = g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusFailed, Error: codeNotFound}, appr)
		return nil, actionOut{}, errors.New(codeNotFound)
	}
	if err := g.recordApproval(ctx, a, d, audit.Result{Status: audit.StatusExecuted}, appr); err != nil {
		return nil, actionOut{}, errors.New(codeUnavailable)
	}
	state, attrs := readView(dev)
	return nil, actionOut{Status: statusExecuted, Read: &readOut{EntityID: dev.EntityID, State: state, Attributes: attrs,
		TemperatureUnit: g.temperatureUnitOf(dev.Category)}}, nil
}

// approvalValidity is how long a confirmation stays valid: the timeout of the request,
// at most the configured upper limit of a wait.
func (g *Gateway) approvalValidity(timeout time.Duration) time.Duration {
	if timeout <= 0 || timeout > g.cfg.ApprovalLimit {
		return g.cfg.ApprovalLimit
	}
	return timeout
}

// criticalRequest tells whether an approval request is critical: by the vocabulary, or on
// a device the household marked, every action except read (SPEC-v0 section 4, step 5).
// Critical requests reach only devices where critical requests are on.
func criticalRequest(d pdp.Decision) bool {
	return evaluator.IsCritical(d.Resource.Category, d.Action) || d.Resource.Critical && d.Action != "read"
}

// retryLater refuses a call that may be made again at a known time: the text says when,
// and the structured content carries retry_after (seconds) and retry_at (RFC 3339). It is
// an error result (isError) with structured content, as MCP allows; the SDK passes both.
func (g *Gateway) retryLater(code, subject, why string, at time.Time) (*sdk.CallToolResult, actionOut, error) {
	left := max(int(math.Ceil(at.Sub(g.cfg.Now()).Seconds())), 0)
	when := at.UTC().Format(time.RFC3339)
	scope := ""
	if subject != "" {
		scope = " " + subject
	}
	text := fmt.Sprintf("%s: %s: you may ask again%s at %s (in %d s); asking earlier is refused without notifying anyone",
		codeDenied, code, scope, when, left)
	if why != "" {
		text += ". " + why + "."
	}
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: text}}},
		actionOut{Status: statusDenied, RetryAfter: left, RetryAt: when}, nil
}

// firstEnd is when the first of the agent's waiting requests ends at the latest (its
// timeout); zero if none is known.
func (g *Gateway) firstEnd(clientID string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	var first time.Time
	for _, w := range g.waits {
		select {
		case <-w.done:
			continue
		default:
		}
		if w.clientID == clientID && !w.expires.IsZero() && (first.IsZero() || w.expires.Before(first)) {
			first = w.expires
		}
	}
	return first
}
