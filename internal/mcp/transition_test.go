// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/intent"
)

// The fingerprint of commands (S3-F3) against the digest of the service call before
// (oldcall_test.go): the same calls are the same, other calls are others.

// fuzzEntities is an entity of each category, of the domain Home Assistant gives it.
var fuzzEntities = map[string]string{
	"light": "light.kitchen", "switch": "switch.pump", "climate": "climate.hall", "cover": "cover.blinds", "gate": "cover.garage",
	"lock": "lock.front", "alarm": "alarm_control_panel.home", "camera": "camera.porch", "media": "media_player.radio",
	"sensor": "sensor.x", "scene": "scene.evening", "script": "script.wake", "other": "number.wallbox",
}

// fuzzActions are every category and action of the vocabulary, in a fixed order.
func fuzzActions() [][2]string {
	var out [][2]string
	for _, c := range slices.Sorted(func(yield func(string) bool) {
		for c := range vocabulary {
			if !yield(c) {
				return
			}
		}
	}) {
		for _, a := range actionsOf(c) {
			out = append(out, [2]string{c, a})
		}
	}
	return out
}

// fuzzParams decodes the parameters of a fuzzed request as exactParams does; nil if they
// are no JSON object.
func fuzzParams(data []byte) (map[string]any, bool) {
	var params map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&params) != nil {
		return nil, false
	}
	return params, true
}

// sameRefusal tells whether the old and the new core refused alike: the same kind of
// error. The texts differ: the old core named the parameters as agents did before.
func sameRefusal(old, now error) bool {
	if old == nil || now == nil {
		return old == nil && now == nil
	}
	return errors.Is(old, errInvalidParams) == errors.Is(now, errInvalidParams) &&
		errors.Is(old, errNotSupported) == errors.Is(now, errNotSupported)
}

// FuzzFingerprint: for two requests of an agent on the same entity, category and action
// in the same household unit, by the names before and sent by the names of the vocabulary
// now (asNew), the old digest is equal exactly when the new fingerprint is, and the old and
// the new core refuse the same requests alike.
func FuzzFingerprint(f *testing.F) {
	actions := fuzzActions()
	units := []string{celsius, fahrenheit, ""}
	for _, seed := range [][2]string{
		{`{"brightness_pct":40}`, `{"brightness_pct":40.0}`}, {`{"brightness_pct":40}`, `{"color_temp_kelvin":2700}`},
		{`{"temperature":21.5}`, `{"temperature":21.50}`}, {`{"temperature":21.5}`, `{"temperature":21.51}`},
		{`{"target_temp_low":18,"target_temp_high":22}`, `{"target_temp_high":22.0,"target_temp_low":18}`},
		{`{"hvac_mode":"heat"}`, `{"hvac_mode":"auto"}`}, {`{"mode":"night"}`, `{"mode":"away"}`},
		{`{"volume_level":0.4}`, `{"volume_level":0.40}`}, {`{"position":0}`, `{"position":-0}`}, {`{}`, `null`},
		{`{"brightness_pct":1e1}`, `{"brightness_pct":10}`}, {`{"volume_level":0.333}`, `{"volume_level":0.33}`},
	} {
		for i := range actions {
			f.Add(uint8(i), uint8(0), []byte(seed[0]), []byte(seed[1]))
		}
	}
	f.Fuzz(func(t *testing.T, which, unitIndex uint8, a, b []byte) {
		ca := actions[int(which)%len(actions)]
		category, action := ca[0], ca[1]
		unit := units[int(unitIndex)%len(units)]
		entity := fuzzEntities[category]
		pa, okA := fuzzParams(a)
		pb, okB := fuzzParams(b)
		if !okA || !okB {
			return
		}
		digest := func(params map[string]any) (old, now string, ok bool) {
			newParams, ok := asNew(category, action, params, unit, nil)
			if !ok {
				return "", "", false
			}
			oldCall, oldErr := oldBuildCall(entity, category, action, params, unit)
			call, err := buildCall(entity, "reg-x", category, action, newParams, unit)
			if !sameRefusal(oldErr, err) {
				t.Fatalf("%s %s %v (now %v) in %q: old %v, now %v", category, action, params, newParams, unit, oldErr, err)
			}
			if err != nil {
				return "", "", false
			}
			old, now = oldCallDigest(category, action, oldCall), fingerprint(call)
			if (old == "") != (now == "") {
				t.Fatalf("%s %s %v: old digest %q, fingerprint %q", category, action, params, old, now)
			}
			return old, now, true
		}
		oldA, nowA, okA := digest(pa)
		oldB, nowB, okB := digest(pb)
		if okA && okB && (oldA == oldB) != (nowA == nowB) {
			t.Fatalf("%s %s in %q: %v and %v the same before: %v, now: %v", category, action, unit, pa, pb, oldA == oldB, nowA == nowB)
		}
	})
}

// The fingerprint at the update (S3-F3): an idempotency key stored by the previous version
// with the digest of the service call names another call now: the same call with the same
// key is idempotency_conflict and sends nothing. A confirmed request executed before the
// update is no repeat of the same call after it: nothing is replayed from the old
// confirmation, the call is checked anew (here: the lock is still open).
func TestTheFingerprintAtTheUpdate(t *testing.T) {
	oldDigest := func(category, action string, params map[string]any) string {
		t.Helper()
		call, err := oldBuildCall(fuzzEntities[category], category, action, params, celsius)
		if err != nil {
			t.Fatal(err)
		}
		return oldCallDigest(category, action, call)
	}
	t.Run("idempotency key", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := context.Background()
		if err := h.intents.Claim(ctx, h.agent.ClientID, directKey, "light.kitchen", oldDigest("light", "turn_on", map[string]any{}), h.now.Now()); err != nil {
			t.Fatal(err)
		}
		if err := h.intents.Settle(ctx, h.agent.ClientID, directKey, intent.KeyExecuted, "", h.now.Now()); err != nil {
			t.Fatal(err)
		}
		_, errText := keyedTurnOn(h, "light.kitchen", directKey)
		if errText != errKeyConflict.Error() {
			t.Errorf("the same call with the key after the update = %q", errText)
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("sent %+v", calls)
		}
		repeatEntry(t, h.lastEntry(), errIdempotencyMismatch)
	})
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprintf("approval journal, update %v", update), func(t *testing.T) {
			h, f := pendingHarness(t)
			h.ha.onCall = func() { h.setState("lock.front_door", "unlocked") }
			ref, _ := pendingUnlock(t, h, f)
			f.end(f.heldIDs()[0], approvedNow(h))
			waitFor(t, func() bool { return len(h.ha.recorded()) == 1 })
			waitFor(t, func() bool {
				out, _ := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref})
				return out["status"] == "executed"
			})
			if update {
				// The row as the previous version wrote it, read by the new one.
				if _, err := h.db.Exec(`UPDATE approval_journal SET params_digest = ?`, oldDigest("lock", "unlock", map[string]any{})); err != nil {
					t.Fatal(err)
				}
			}
			h.url = h.serve(h.log)
			out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"})
			switch {
			case !update && (errText != "" || out["status"] != "already_executed"):
				t.Errorf("the same call before the update = %v, %q; want already_executed", out, errText)
			case update && errText != "failed: "+errAlreadyInState:
				// No replay of the old confirmation: the call is checked anew, and the lock
				// is still open.
				t.Errorf("the same call after the update = %v, %q; want %s", out, errText, errAlreadyInState)
			}
			if len(f.requests()) != 1 {
				t.Errorf("asked %d times, want once", len(f.requests()))
			}
			if n := len(h.ha.recorded()); n != 1 {
				t.Errorf("sent %d times, want once", n)
			}
		})
	}
}
