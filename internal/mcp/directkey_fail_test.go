// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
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
