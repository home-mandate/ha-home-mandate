// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"

	"github.com/home-mandate/spec/jcs"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The core decides what is executed and sends it as a neutral command (#238 step 3): the
// action on one resource, with the identity the decision used, the parameters in the
// vocabulary's names and units (commandnames.go) and a deadline. It goes to the adapter
// through platform.Dispatch only, which never sends it twice and bounds the call; the
// adapter knows the platform's services, narrows and reports an outcome (dispatch,
// failureOf).

// plannedCall is an action the core decided, with the agent's parameter names and the
// values checked against the vocabulary (actions.go). It goes from the decision through
// an approval to the execution unchanged.
type plannedCall struct {
	EntityID, Category, Action string
	// Identity is the resource's identity in the directory the decision used (for a
	// confirmed action: when it was requested); empty if it has none.
	Identity string
	// Params are the agent's names with the checked values as checkParams returns them;
	// the mode of arming is one of them.
	Params map[string]any
	// Unit is the household's temperature unit the values were checked in; it names the
	// temperatures of the command.
	Unit string
}

// readCall is the call of a read: it has no command, but repeats are told apart by the
// same fingerprint as actions.
func readCall(entityID, category string) plannedCall {
	return plannedCall{EntityID: entityID, Category: category, Action: "read"}
}

// fingerprint is the digest of a call as its command would carry it (S3-F3): the ID,
// category, action and the parameters by their names in the vocabulary, numbers in whole
// steps of its unit (SPEC-v0 section 4.5), canonicalised (RFC 8785), so that 50 and 50.0
// or another order are the same call; 21.5 degrees are 2150, a volume level of 0.4 is 40.
// The identity is not part of it. It is empty if the call has no command, which never
// happens for a call buildCall made.
//
// It replaced the digest over Home Assistant's service call: a request open across the
// update, repeated after it, is asked again, and its idempotency key names another call.
func fingerprint(call plannedCall) string {
	params, err := commandParams(call)
	if err != nil {
		return ""
	}
	values := make(map[string]any, len(params))
	for name, v := range params {
		if v.Kind == platform.KindText {
			values[name] = v.Text
			continue
		}
		values[name] = json.Number(strconv.FormatInt(int64(v.Number), 10))
	}
	digest, err := jcs.Digest(map[string]any{"id": call.EntityID, "category": call.Category, "action": call.Action, "params": values})
	if err != nil {
		return ""
	}
	return digest
}

// commandIDBytes is how many random bytes a command ID has: "cmd_" and 32 hex digits.
const commandIDBytes = 16

// newCommandID returns a fresh random ID of a command, for the logs; crypto/rand never
// fails.
func newCommandID() string {
	b := make([]byte, commandIDBytes)
	_, _ = rand.Read(b)
	return "cmd_" + hex.EncodeToString(b)
}

// newCommand returns the command of call, due at deadline.
func newCommand(call plannedCall, deadline time.Time) (platform.Command, error) {
	params, err := commandParams(call)
	if err != nil {
		return platform.Command{}, err
	}
	return platform.Command{ID: newCommandID(), Target: platform.Target{ID: call.EntityID, Identity: call.Identity, Category: call.Category},
		Action: call.Action, Params: params, Deadline: deadline}, nil
}

// deadline is when a command sent at now ends: after CallTimeout, and not after expires
// if set (the end of a confirmation's validity). It is on the real clock, which Dispatch
// bounds the call by, as before commands.
func (g *Gateway) deadline(now, expires time.Time) time.Time {
	d := now.Add(g.cfg.CallTimeout)
	if !expires.IsZero() && expires.Before(d) {
		return expires
	}
	return d
}

// detailInvalidCommand is the detail of a command the core built wrongly: refused before
// the adapter, nothing sent.
const detailInvalidCommand = "the core built an invalid command"

// send carries out call as one command through platform.Dispatch, bounded by deadline,
// and returns the command's ID and the outcome as Dispatch reads it. A command the core
// cannot build, or one that fails platform.CheckCommand, is a bug: logged, and refused by
// the adapter's rules, never sent. One whose deadline has passed is not sent (Dispatch).
// The clock is read once, so that a deadline passing during the check is never taken for
// an invalid command.
func (g *Gateway) send(ctx context.Context, call plannedCall, expires time.Time) (string, platform.Result) {
	now := time.Now()
	c, err := newCommand(call, g.deadline(now, expires))
	if err == nil {
		err = checkUnlessEnded(c, now)
	}
	if err != nil {
		g.cfg.Logger.Error("invalid command, not sent", "entity_id", call.EntityID, "category", call.Category, "action", call.Action, "error", err)
		return c.ID, platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: detailInvalidCommand}
	}
	return c.ID, platform.Dispatch(ctx, g.cfg.HA, c)
}

// checkUnlessEnded checks c with platform.CheckCommand at now, unless its deadline has
// passed by now: such a command is left to Dispatch, which does not send it.
func checkUnlessEnded(c platform.Command, now time.Time) error {
	if !now.Before(c.Deadline) {
		return nil
	}
	return platform.CheckCommand(c, coreVocabulary{}, now)
}

// coreVocabulary is the core's vocabulary (vocabulary) as platform.CheckCommand reads it.
type coreVocabulary struct{}

var _ platform.Vocabulary = coreVocabulary{}

// Category reports whether the core knows category.
func (coreVocabulary) Category(category string) bool {
	_, ok := vocabulary[category]
	return ok
}

// Action reports whether category has action in the core's vocabulary.
func (coreVocabulary) Action(category, action string) bool {
	_, ok := vocabulary[category][action]
	return ok
}

// CommandFor is the command the core sends for an agent's request on target: params as
// the agent gave them, checked as perform_action checks them, in the household's
// temperatureUnit, due at deadline. Its error is the one the agent gets. It exists for the
// equivalence test of the core with the Home Assistant adapter (cmd/home-mandate), which
// may import both; the gateway itself does not use it.
func CommandFor(target platform.Target, action string, params map[string]any, temperatureUnit string, deadline time.Time) (platform.Command, error) {
	call, err := buildCall(target.ID, target.Identity, target.Category, action, params, temperatureUnit)
	if err != nil {
		return platform.Command{}, err
	}
	return newCommand(call, deadline)
}
