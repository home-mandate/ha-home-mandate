// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// unsettledKeys stores keys but never their outcome, as a database that fails after the
// call.
type unsettledKeys struct{ Keys }

func (unsettledKeys) Settle(context.Context, string, string, string, string, time.Time) error {
	return errors.New("database is locked")
}

// An outcome that cannot be stored leaves the key running: logged, and a repeat is
// outcome_unknown without sending again.
func TestAnOutcomeNotStoredLeavesTheKeyUnknown(t *testing.T) {
	h := newHarness(t, nil)
	var logs bytes.Buffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.url = h.serve(h.log)
	h.gw.mu.Lock()
	h.gw.cfg.Keys = unsettledKeys{h.intents}
	h.gw.mu.Unlock()
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusExecuted {
		t.Fatalf("first call = %v, %q", out, errText)
	}
	if !strings.Contains(logs.String(), "outcome of an idempotency key not stored") {
		t.Errorf("log = %s", logs.String())
	}
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); !strings.HasPrefix(errText, "failed: outcome_unknown (earlier result of ") {
		t.Errorf("repeat = %q", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 1 {
		t.Errorf("Home Assistant calls = %+v, want 1", calls)
	}
}

// failingKeys can neither read nor store a key.
type failingKeys struct{ Keys }

func (failingKeys) Claim(context.Context, string, string, string, string, time.Time) error {
	return errors.New("disk full")
}

// A key that cannot be stored refuses the action: nothing is sent, the entry says why.
func TestAKeyThatCannotBeStoredRefusesTheAction(t *testing.T) {
	h := newHarness(t, nil)
	h.gw.mu.Lock()
	h.gw.cfg.Keys = failingKeys{h.intents}
	h.gw.mu.Unlock()
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeUnavailable {
		t.Errorf("call = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errIdempotencyStore {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant calls = %+v", calls)
	}
}

// unreleasedKeys cannot release a key.
type unreleasedKeys struct{ Keys }

func (unreleasedKeys) Release(context.Context, string, string) error {
	return errors.New("database is locked")
}

// A key that cannot be released keeps the refusal it was told, logged; a repeat gets it as
// earlier, never outcome_unknown, and sends nothing.
func TestAKeyThatCannotBeReleasedKeepsTheRefusal(t *testing.T) {
	h := newHarness(t, nil)
	var logs bytes.Buffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.intentsOverride = failingIntents{}
	h.url = h.serve(h.log)
	h.gw.mu.Lock()
	h.gw.cfg.Keys = unreleasedKeys{h.intents}
	h.gw.mu.Unlock()
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeUnavailable {
		t.Fatalf("first call = %q", errText)
	}
	if !strings.Contains(logs.String(), "not released") {
		t.Errorf("log = %s", logs.String())
	}
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); !strings.HasPrefix(errText, codeUnavailable+" (earlier result of ") {
		t.Errorf("repeat = %q", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant calls = %+v", calls)
	}
}

// boundedKeys records whether every write of a key ran with a deadline and without the
// agent's end; giveUp, if set, ends the agent's request right after the claim committed,
// and the claim then reports what its context says, as a driver may.
type boundedKeys struct {
	Keys
	mu        sync.Mutex
	unbounded []string
	giveUp    func()
}

func (k *boundedKeys) check(ctx context.Context, what string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		k.unbounded = append(k.unbounded, what)
	}
}

func (k *boundedKeys) Claim(ctx context.Context, clientID, key, entityID, digest string, now time.Time) error {
	k.check(ctx, "claim")
	if err := k.Keys.Claim(context.WithoutCancel(ctx), clientID, key, entityID, digest, now); err != nil {
		return err
	}
	if k.giveUp != nil {
		k.giveUp()
	}
	return ctx.Err()
}

func (k *boundedKeys) Settle(ctx context.Context, clientID, key, status, code string, now time.Time) error {
	k.check(ctx, "settle")
	return k.Keys.Settle(ctx, clientID, key, status, code, now)
}

func (k *boundedKeys) Release(ctx context.Context, clientID, key string) error {
	k.check(ctx, "release")
	return k.Keys.Release(ctx, clientID, key)
}

// The writes of a key are bounded, also those that hold the key's lock: claim, settle and
// release.
func TestKeyWritesAreBounded(t *testing.T) {
	h := newHarness(t, nil)
	keys := &boundedKeys{Keys: h.intents}
	h.gw.mu.Lock()
	h.gw.cfg.Keys = keys
	h.gw.mu.Unlock()
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusExecuted {
		t.Fatalf("executed call = %v, %q", out, errText)
	}
	h.ha.set(func(f *fakeHA) { f.err = hass.ErrDisconnected })
	if _, errText := keyedTurnOn(h, "light.kitchen", "lights-0002"); errText != codeFailed {
		t.Fatalf("call not sent = %q", errText)
	}
	keys.mu.Lock()
	defer keys.mu.Unlock()
	if len(keys.unbounded) != 0 {
		t.Errorf("unbounded key writes: %v", keys.unbounded)
	}
}

// ctxHA sends nothing once the call's context has ended, as hass.Client does before it
// writes: the context's error alone, without hass.ErrOutcomeUnknown.
type ctxHA struct{ *fakeHA }

func (c ctxHA) CallService(ctx context.Context, call hass.ServiceCall) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.fakeHA.CallService(ctx, call)
}

// A claim committed just as the agent gives up is no claim left running: the request goes
// on as one given up, nothing is sent, and the key is free again; a repeat executes
// instead of answering outcome_unknown.
func TestAKeyClaimedAsTheAgentGivesUpIsNotLeftRunning(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	h.gw.mu.Lock()
	h.gw.cfg.Keys = &boundedKeys{Keys: h.intents, giveUp: cancel}
	h.gw.cfg.HA = h.adapter(ctxHA{h.ha})
	h.gw.mu.Unlock()
	d, err := h.gw.enforce(context.Background(), h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = h.gw.executeOnce(ctx, h.agent, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"},
		directKey, guard{token: h.token})
	if err == nil || err.Error() != codeFailed {
		t.Errorf("executeOnce = %v", err)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Fatalf("%d calls", n)
	}
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
		t.Errorf("repeat = %v, %q", out, errText)
	}
}
