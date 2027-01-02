// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// Tests of the commands the core sends (#238 step 3): their shape, the parameters as the
// agent gave them (#238 step 4), the outcomes as the core records them, and executors
// that break the contract.

// commandExecutor is an executor of the platform contract as the gateway's HA: Connected
// comes from the harness's Home Assistant.
type commandExecutor struct {
	platform.Executor
	ha *fakeHA
}

func (c commandExecutor) Connected() bool { return c.ha.Connected() }

// useExecutor makes the gateway send its commands to e.
func (h *harness) useExecutor(e platform.Executor) {
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	h.gw.cfg.HA = commandExecutor{Executor: e, ha: h.ha}
}

// countingExecutor counts the calls of Execute before it passes them on.
type countingExecutor struct {
	platform.Executor
	calls atomic.Int32
}

func (c *countingExecutor) Execute(ctx context.Context, cmd platform.Command) platform.Result {
	c.calls.Add(1)
	return c.Executor.Execute(ctx, cmd)
}

func numberValue(n float64) platform.Value {
	return platform.Value{Kind: platform.KindNumber, Number: n}
}
func textValue(s string) platform.Value { return platform.Value{Kind: platform.KindText, Text: s} }

// The checked parameters go into the command as they are: the vocabulary's names, integers
// as numbers of steps, texts as texts.
func TestCommandParams(t *testing.T) {
	tests := []struct {
		name             string
		category, action string
		unit             string
		params           map[string]any
		want             map[string]platform.Value
	}{
		{"none", "light", "turn_on", celsius, nil, nil},
		{"empty", "light", "turn_on", celsius, map[string]any{}, nil},
		{"brightness", "light", "set", "", map[string]any{"brightness": int64(40), "color_temp_kelvin": int64(2700)},
			map[string]platform.Value{"brightness": numberValue(40), "color_temp_kelvin": numberValue(2700)}},
		{"setpoint", "climate", "set_temperature", celsius, map[string]any{"temperature": int64(2150)},
			map[string]platform.Value{"temperature": numberValue(2150)}},
		{"setpoint, unit unknown", "climate", "set_temperature", "", map[string]any{"temperature": int64(-1)},
			map[string]platform.Value{"temperature": numberValue(-1)}},
		{"range", "climate", "set_temperature", celsius, map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2233)},
			map[string]platform.Value{"temperature_low": numberValue(1800), "temperature_high": numberValue(2233)}},
		{"setpoint in Fahrenheit", "climate", "set_temperature", fahrenheit, map[string]any{"temperature_f": int64(7050)},
			map[string]platform.Value{"temperature_f": numberValue(7050)}},
		{"range in Fahrenheit", "climate", "set_temperature", fahrenheit, map[string]any{"temperature_low_f": int64(6400), "temperature_high_f": int64(7200)},
			map[string]platform.Value{"temperature_low_f": numberValue(6400), "temperature_high_f": numberValue(7200)}},
		{"mode", "climate", "set_mode", "", map[string]any{"mode": "auto"}, map[string]platform.Value{"mode": textValue("auto")}},
		{"position", "cover", "set_position", "", map[string]any{"position": int64(100)}, map[string]platform.Value{"position": numberValue(100)}},
		{"arm", "alarm", "arm", "", map[string]any{"mode": "away"}, map[string]platform.Value{"mode": textValue("away")}},
		{"volume", "media", "set_volume", "", map[string]any{"volume": int64(33)}, map[string]platform.Value{"volume": numberValue(33)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := commandParams(plannedCall{Category: tc.category, Action: tc.action, Params: tc.params, Unit: tc.unit})
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("commandParams = %#v, %v\nwant %#v", got, err, tc.want)
			}
		})
	}
	for name, call := range map[string]plannedCall{
		"a name the action does not take": {Category: "light", Action: "turn_on", Params: map[string]any{"brightness": int64(50)}},
		"an old name":                     {Category: "light", Action: "set", Params: map[string]any{"brightness_pct": int64(50)}},
		"a number not checked":            {Category: "media", Action: "set_volume", Params: map[string]any{"volume": 33.0}},
		"a JSON number not checked":       {Category: "media", Action: "set_volume", Params: map[string]any{"volume": json.Number("33")}},
		"number for a text":               {Category: "alarm", Action: "arm", Params: map[string]any{"mode": 1}},
	} {
		if got, err := commandParams(call); err == nil {
			t.Errorf("%s: %v, want an error", name, got)
		}
	}
}

// A parameter the action does not take is refused before any command is built, as
// invalid_params (errInvalidParams): nothing reaches the adapter.
func TestAParameterTheActionDoesNotTakeIsRefusedBeforeACommand(t *testing.T) {
	if _, err := buildCall("light.kitchen", "", "light", "turn_on", map[string]any{"brightness": 50}, celsius); !errors.Is(err, errInvalidParams) {
		t.Errorf("buildCall = %v, want invalid_params", err)
	}
	h := newHarness(t, nil)
	e := fake.NewExecutor()
	h.useExecutor(e)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on",
		"params": map[string]any{"brightness": 50}})
	if errText != `invalid_params: unknown parameter "brightness"` {
		t.Errorf("perform_action = %q", errText)
	}
	if got := e.Commands(); len(got) != 0 {
		t.Errorf("commands %+v", got)
	}
}

// The command the core sends: one target with the identity of its decision, the action,
// the parameters in the vocabulary's names and steps, and a deadline within CallTimeout; a
// new ID for every call. Also through JSON, as to an adapter in another process.
func TestTheCoreSendsANeutralCommand(t *testing.T) {
	for _, wire := range []string{"direct", "json"} {
		t.Run(wire, func(t *testing.T) {
			h := newHarness(t, nil)
			h.changeDevice("light.kitchen", func(d *testDevice) { d.Identity = "reg-kitchen" })
			e := fake.NewExecutor()
			var ex platform.Executor = e
			if wire == "json" {
				ex = fake.ExecutorJSON(t, e)
			}
			h.useExecutor(ex)
			before := time.Now()
			calls := []map[string]any{
				{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 40, "color_temp_kelvin": 2700}},
				{"entity_id": "climate.living_room", "action": "set_temperature", "params": map[string]any{"temperature": 2150}},
				{"entity_id": "light.kitchen", "action": "turn_off"},
			}
			for _, args := range calls {
				if out, errText := h.call(h.session(), "perform_action", args); errText != "" || out["status"] != statusExecuted {
					t.Fatalf("%v: %v, %q", args, out, errText)
				}
			}
			after := time.Now()
			got := e.Sent()
			want := []platform.Command{
				{Target: platform.Target{ID: "light.kitchen", Identity: "reg-kitchen", Category: "light"}, Action: "set",
					Params: map[string]platform.Value{"brightness": numberValue(40), "color_temp_kelvin": numberValue(2700)}},
				{Target: platform.Target{ID: "climate.living_room", Category: "climate"}, Action: "set_temperature",
					Params: map[string]platform.Value{"temperature": numberValue(2150)}},
				{Target: platform.Target{ID: "light.kitchen", Identity: "reg-kitchen", Category: "light"}, Action: "turn_off"},
			}
			if len(got) != len(want) {
				t.Fatalf("sent %+v", got)
			}
			ids := map[string]bool{}
			for i, c := range got {
				if !strings.HasPrefix(c.ID, "cmd_") || len(c.ID) != 36 || ids[c.ID] {
					t.Errorf("ID %q", c.ID)
				}
				ids[c.ID] = true
				if c.Deadline.Before(before.Add(testCallTimeout)) || c.Deadline.After(after.Add(testCallTimeout)) {
					t.Errorf("deadline %v, want CallTimeout after the call", c.Deadline)
				}
				if c.Target != want[i].Target || c.Action != want[i].Action || !maps.Equal(c.Params, want[i].Params) {
					t.Errorf("command %d = %+v\nwant %+v", i, c, want[i])
				}
			}
		})
	}
}

// A temperature in a household that uses degrees Fahrenheit goes with the names of that
// unit.
func TestATemperatureInFahrenheit(t *testing.T) {
	h := newHarness(t, nil)
	h.mu.Lock()
	h.unit = fahrenheit
	h.mu.Unlock()
	e := fake.NewExecutor()
	h.useExecutor(e)
	if _, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature_low_f": 6400, "temperature_high_f": 7250}}); errText != "" {
		t.Fatal(errText)
	}
	want := map[string]platform.Value{"temperature_low_f": numberValue(6400), "temperature_high_f": numberValue(7250)}
	if got := e.Sent(); len(got) != 1 || !maps.Equal(got[0].Params, want) {
		t.Errorf("sent %+v", got)
	}
}

// What the core records for each outcome of a command (S3-F4): the audit codes of the time
// before commands, and the idempotency key kept only if the command may have been sent.
func TestTheOutcomesOfACommand(t *testing.T) {
	tests := []struct {
		outcome platform.Outcome
		answer  string // the agent's error; empty: executed
		code    string // the audit's error
		kept    bool
	}{
		{platform.OutcomeDone, "", "", true},
		{platform.OutcomeNotSent, codeFailed, errHAUnavailable, false},
		{platform.OutcomeRefusedByAdapter, codeFailed, errHAError, false},
		{platform.OutcomeRefusedByPlatform, codeFailed, errHAError, true},
		{platform.OutcomeUnknown, errLostAnswer, approval.ErrorOutcomeUnknown, true},
		{"maybe_done", errLostAnswer, approval.ErrorOutcomeUnknown, true},
	}
	for _, tc := range tests {
		t.Run(string(tc.outcome), func(t *testing.T) {
			h := newHarness(t, nil)
			e := fake.NewExecutor(platform.Result{Outcome: tc.outcome, Detail: "secret\nlevel=ERROR"})
			h.useExecutor(e)
			out, errText := keyedTurnOn(h, "light.kitchen", directKey)
			if errText != tc.answer || tc.answer == "" && out["status"] != statusExecuted {
				t.Errorf("perform_action = %v, %q; want %q", out, errText, tc.answer)
			}
			e2 := h.lastEntry()
			if tc.code == "" && path(e2, "result", "status") != "executed" ||
				tc.code != "" && (path(e2, "result", "status") != "failed" || path(e2, "result", "error") != tc.code) {
				t.Errorf("audit entry = %s", mustJSON(e2))
			}
			if _, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now()); err != nil || kept != tc.kept {
				t.Errorf("key kept = %v, %v; want %v", kept, err, tc.kept)
			}
			// Never sent twice: a kept key answers the repeat itself.
			keyedTurnOn(h, "light.kitchen", directKey)
			if n, want := len(e.Commands()), map[bool]int{true: 1, false: 2}[tc.kept]; n != want {
				t.Errorf("%d commands, want %d", n, want)
			}
		})
	}
}

// Executors that break the contract, through the whole core: one audit entry per request,
// the device's turn always given back, an outcome that may have been sent keeps the key
// and is never sent again, and a hanging adapter holds the core at most until the deadline
// and the grace of Dispatch.
func TestHostileExecutorsThroughTheCore(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	want := map[string]string{
		"panics": approval.ErrorOutcomeUnknown, "panics with an error": approval.ErrorOutcomeUnknown,
		"panics with nil": approval.ErrorOutcomeUnknown, "ends its goroutine": approval.ErrorOutcomeUnknown,
		"lies not_sent": errHAUnavailable, "changes the command": "", "keeps the params": "",
		"hangs, then claims done": approval.ErrorOutcomeUnknown, "ignores ctx": approval.ErrorOutcomeUnknown,
		"done after the deadline": approval.ErrorOutcomeUnknown,
	}
	hostile := fake.HostileExecutors(release)
	if len(hostile) != len(want) {
		t.Fatalf("%d hostile executors, %d expected", len(hostile), len(want))
	}
	for name, e := range hostile {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			counted := &countingExecutor{Executor: e}
			h.useExecutor(counted)
			h.gw.mu.Lock()
			h.gw.cfg.CallTimeout = 200 * time.Millisecond
			h.gw.mu.Unlock()
			before := len(h.entries())
			start := time.Now()
			_, errText := keyedTurnOn(h, "light.kitchen", directKey)
			if took := time.Since(start); took > promptly {
				t.Errorf("took %v", took)
			}
			entries := h.entries()
			if n := len(entries) - before; n != 1 {
				t.Errorf("%d audit entries, want 1", n)
			}
			e2 := entries[len(entries)-1]
			code := want[name]
			if code == "" && (errText != "" || path(e2, "result", "status") != "executed") ||
				code != "" && path(e2, "result", "error") != code {
				t.Errorf("perform_action = %q, audit entry = %s; want %q", errText, mustJSON(e2), code)
			}
			if n := h.gw.gates.size(); n != 0 {
				t.Errorf("%d turns held", n)
			}
			_, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now())
			if err != nil || kept != (code != errHAUnavailable) {
				t.Errorf("key kept = %v, %v", kept, err)
			}
			keyedTurnOn(h, "light.kitchen", directKey)
			if n, want := counted.calls.Load(), map[bool]int32{true: 1, false: 2}[kept]; n != want {
				t.Errorf("Execute called %d times, want %d", n, want)
			}
		})
	}
}

// A resource that became another device after the last check of the core (its identity
// changed under the same ID) is refused by the adapter: recorded as ha_error, nothing sent,
// the key free again. What the core sees itself, it refuses itself
// (TestTheCoreRefusesAnotherDeviceUnderTheSameID).
func TestAnotherDeviceUnderTheSameIDIsRefused(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		h := newHarness(t, nil)
		h.changeDevice("light.kitchen", func(d *testDevice) { d.Identity = "reg-1" })
		h.setAdapterIdentity("light.kitchen", "reg-2")
		if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeFailed {
			t.Errorf("perform_action = %q", errText)
		}
		if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errHAError {
			t.Errorf("audit entry = %s", mustJSON(e))
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("sent %+v", calls)
		}
		if _, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now()); err != nil || kept {
			t.Errorf("key kept = %v, %v", kept, err)
		}
		h.setAdapterIdentity("light.kitchen", "reg-1")
		if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
			t.Errorf("with the identity back: %v, %q", out, errText)
		}
	})
	t.Run("confirmed", func(t *testing.T) {
		h, f := heldHarness(t, nil)
		h.changeDevice("lock.front_door", func(d *testDevice) { d.Identity = "reg-lock" })
		ref, _ := pendingUnlock(t, h, f)
		id := f.heldIDs()[0]
		h.setAdapterIdentity("lock.front_door", "reg-new-lock")
		f.end(id, approvedNow(h))
		out, errText := settledStatus(t, h, ref)
		if answer := statusText(out, errText); answer != codeFailed {
			t.Errorf("approval_status = %q", answer)
		}
		if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "error") != errHAError {
			t.Errorf("audit entry = %s", mustJSON(e))
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("sent %+v", calls)
		}
	})
}

// Another device under the ID that was decided on is gone for the core, as in a read: nothing
// reaches the adapter, direct or confirmed, and nobody reads the other device on the
// confirmation for the first. An identity that appears or goes is another one too. The adapter
// of this test would carry it out: it still has the device of before.
func TestTheCoreRefusesAnotherDeviceUnderTheSameID(t *testing.T) {
	for name, id := range map[string][2]string{"another": {"reg-1", "reg-2"}, "one appears": {"", "reg-2"}, "it goes": {"reg-1", ""}} {
		before := func(d *testDevice) { d.Identity = id[0] }
		after := func(d *testDevice) { d.Identity = id[1] }
		refused := func(t *testing.T, h *harness, answer, want string) {
			t.Helper()
			if answer != want {
				t.Errorf("answer = %q, want %q", answer, want)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != codeNotFound {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if sent := h.ha.recorded(); len(sent) != 0 {
				t.Errorf("sent %+v", sent)
			}
		}
		t.Run("direct/"+name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.changeDevice("light.kitchen", before)
			h.setAdapterIdentity("light.kitchen", id[0])
			s := h.session()
			h.catalog.onNextLookup(func() { h.changeDevice("light.kitchen", after) })
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			refused(t, h, errText, codeFailed+": "+codeNotFound)
		})
		t.Run("confirmed/"+name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.changeDevice("lock.front_door", before)
			h.setAdapterIdentity("lock.front_door", id[0])
			ref, _ := pendingUnlock(t, h, f)
			held := f.heldIDs()[0]
			h.changeDevice("lock.front_door", after)
			f.end(held, approvedNow(h))
			out, errText := settledStatus(t, h, ref)
			refused(t, h, statusText(out, errText), codeFailed+": "+codeNotFound)
		})
		// The state is that of the other device; the confirmation was not for it.
		read := func(t *testing.T, want string, hook func(h *harness, change func())) {
			f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
			h := askReadHarness(t, f, 0)
			h.changeDevice("lock.front_door", before)
			hook(h, func() { h.changeDevice("lock.front_door", after) })
			out, errText := readLock(h)
			refused(t, h, errText, want)
			if out["state"] != nil {
				t.Errorf("the agent got %v", out)
			}
		}
		t.Run("confirmed read/"+name, func(t *testing.T) {
			read(t, codeFailed+": "+codeNotFound, func(h *harness, change func()) { h.catalog.onNextLookup(change) })
		})
		// The change comes after the checks that follow the confirmation (the sixth
		// lookup): the read itself refuses.
		t.Run("confirmed read, late/"+name, func(t *testing.T) {
			read(t, codeNotFound, func(h *harness, change func()) {
				for range 5 {
					next := change
					change = func() { h.catalog.onNextLookup(next) }
				}
				h.catalog.onNextLookup(change)
			})
		})
	}
}

// A command the core built wrongly is never sent: logged, recorded as ha_error, not sent.
func TestAnInvalidCommandIsNotSent(t *testing.T) {
	h := newHarness(t, nil)
	var buf syncBuffer
	h.gw.mu.Lock()
	h.gw.cfg.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	h.gw.mu.Unlock()
	e := fake.NewExecutor()
	h.useExecutor(e)
	d, err := h.gw.enforce(context.Background(), h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]plannedCall{
		"unknown category": {EntityID: "light.kitchen", Category: "toaster", Action: "turn_on"},
		"no name":          {EntityID: "light.kitchen", Category: "light", Action: "turn_on", Params: map[string]any{"x": paramMarker}},
		"invalid value": {EntityID: "light.kitchen", Category: "light", Action: "set",
			Params: map[string]any{"brightness_pct": paramMarker}},
	} {
		_, _, err = h.gw.execute(context.Background(), h.agent, d, call, approvalRef{}, guard{token: h.token})
		if err == nil || err.Error() != codeFailed {
			t.Errorf("%s: execute = %v", name, err)
		}
		if e := h.lastEntry(); path(e, "result", "error") != errHAError {
			t.Errorf("%s: audit entry = %s", name, mustJSON(e))
		}
	}
	if got := e.Commands(); len(got) != 0 {
		t.Errorf("commands %+v", got)
	}
	if !strings.Contains(buf.String(), "invalid command, not sent") {
		t.Errorf("log: %s", buf.String())
	}
	if strings.Contains(buf.String(), paramMarker) {
		t.Errorf("the log repeats a parameter value: %s", buf.String())
	}
}

// paramMarker is a parameter value the log must not repeat.
const paramMarker = "value-not-for-the-log-4711"

// syncBuffer is a bytes.Buffer for concurrent writers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// A confirmed command ends with its confirmation when that comes before CallTimeout; one
// whose confirmation ended is not sent (ha_unavailable).
func TestTheDeadlineOfACommand(t *testing.T) {
	h := newHarness(t, nil)
	e := fake.NewExecutor()
	h.useExecutor(e)
	now := time.Now()
	expires := now.Add(5 * time.Second)
	if g := h.gw.deadline(now, expires); !g.Equal(expires) {
		t.Errorf("deadline %v, want the confirmation's end %v", g, expires)
	}
	if g := h.gw.deadline(now, now.Add(time.Hour)); !g.Equal(now.Add(testCallTimeout)) {
		t.Errorf("deadline %v, want CallTimeout after now", g)
	}
	if g := h.gw.deadline(now, time.Time{}); !g.Equal(now.Add(testCallTimeout)) {
		t.Errorf("deadline %v without a confirmation", g)
	}
	call := plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"}
	if _, r := h.gw.send(context.Background(), call, time.Now().Add(-time.Second)); r.Outcome != platform.OutcomeNotSent {
		t.Errorf("past deadline: %+v", r)
	}
	if got := e.Commands(); len(got) != 0 {
		t.Errorf("commands %+v", got)
	}
}

// CallTimeout cannot exceed the horizon of a command's deadline: New lowers it and says so.
func TestTheCallTimeoutStaysWithinTheHorizon(t *testing.T) {
	for _, tc := range []struct{ set, want time.Duration }{
		{0, defaultCallTimeout}, {time.Second, time.Second}, {platform.MaxCommandHorizon, platform.MaxCommandHorizon},
		{platform.MaxCommandHorizon + time.Nanosecond, platform.MaxCommandHorizon}, {time.Hour, platform.MaxCommandHorizon},
	} {
		var buf syncBuffer
		g := New(Config{CallTimeout: tc.set, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
		if g.cfg.CallTimeout != tc.want {
			t.Errorf("CallTimeout %v => %v, want %v", tc.set, g.cfg.CallTimeout, tc.want)
		}
		if lowered := strings.Contains(buf.String(), "call timeout above the horizon"); lowered != (tc.set > platform.MaxCommandHorizon) {
			t.Errorf("CallTimeout %v: log %q", tc.set, buf.String())
		}
	}
}

// The main paths through JSON to an adapter, as to one in another process: it gets each
// command once, as the agent asked for it. The service calls the Home Assistant adapter
// makes of these commands are in its tests (TestTheExecutorMapsEveryAction).
func TestTheCoreOverJSON(t *testing.T) {
	h, f := heldHarness(t, nil)
	h.useExecutor(fake.ExecutorJSON(t, h.adapter(h.ha)))
	for _, args := range []map[string]any{
		{"entity_id": "light.kitchen", "action": "turn_on"},
		{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 40}},
		{"entity_id": "climate.living_room", "action": "set_temperature", "params": map[string]any{"temperature_low": 1800, "temperature_high": 2250}},
	} {
		if out, errText := h.call(h.session(), "perform_action", args); errText != "" || out["status"] != statusExecuted {
			t.Fatalf("%v: %v, %q", args, out, errText)
		}
	}
	ref, _ := pendingUnlock(t, h, f)
	f.end(f.heldIDs()[0], approvedNow(h))
	if out, errText := settledStatus(t, h, ref); errText != "" || out["status"] != statusExecuted {
		t.Fatalf("confirmed: %v, %q", out, errText)
	}
	number := func(n float64) platform.Value { return platform.Value{Kind: platform.KindNumber, Number: n} }
	want := []any{
		[4]any{"light", "turn_on", "light.kitchen", 0},
		[4]any{"light", "set", "light.kitchen", map[string]platform.Value{"brightness": number(40)}},
		[4]any{"climate", "set_temperature", "climate.living_room", map[string]platform.Value{"temperature_low": number(1800), "temperature_high": number(2250)}},
		[4]any{"lock", "unlock", "lock.front_door", 0},
	}
	calls := h.ha.recorded()
	if len(calls) != len(want) {
		t.Fatalf("calls %+v", calls)
	}
	for i, c := range calls {
		got := [4]any{c.Target.Category, c.Action, c.Target.ID, c.Params}
		if len(c.Params) == 0 {
			got[3] = 0
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("call %d = %#v\nwant %#v", i, got, want[i])
		}
	}
}

// PlanFor is the plan perform_action makes of the same request: the parameters of the
// evaluation are the request's, the fingerprint is that of the call, the command carries
// them; it refuses with the error the agent gets, before the decision and after it.
func TestPlanFor(t *testing.T) {
	due := time.Now().Add(time.Minute)
	target := platform.Target{ID: "light.kitchen", Identity: "reg-1", Category: "light"}
	p, err := PlanFor(target, nil, "set", map[string]any{"brightness": json.Number("40.0")}, celsius, due)
	if err != nil {
		t.Fatal(err)
	}
	want := platform.Command{ID: p.Command.ID, Target: target, Action: "set", Deadline: due,
		Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}}
	if !reflect.DeepEqual(p.Command, want) || !strings.HasPrefix(p.Command.ID, "cmd_") {
		t.Errorf("command = %+v, want %+v", p.Command, want)
	}
	if !maps.Equal(p.Parameters, integers(map[string]int64{"brightness": 40})) {
		t.Errorf("parameters = %v", p.Parameters)
	}
	call := plannedCall{EntityID: "light.kitchen", Category: "light", Action: "set", Params: map[string]any{"brightness": int64(40)}}
	if p.Fingerprint == "" || p.Fingerprint != fingerprint(call) {
		t.Errorf("fingerprint = %q, want %q", p.Fingerprint, fingerprint(call))
	}
	onOff := map[string]platform.ActionCap{"set": {Modes: []string{"onoff"}}}
	for _, tc := range []struct {
		target platform.Target
		caps   map[string]platform.ActionCap
		action string
		params map[string]any
		unit   string
		want   error
	}{
		{target, nil, "set", map[string]any{"brightness": json.Number("101")}, celsius, errInvalidParams},
		{target, nil, "set", map[string]any{"brightness_pct": json.Number("40")}, celsius, errInvalidParams},
		{target, nil, "unlock", nil, celsius, errInvalidParams},
		{target, nil, "read", nil, celsius, errInvalidParams},
		{target, onOff, "set", map[string]any{"brightness": json.Number("40")}, celsius, errNotSupported},
		{platform.Target{ID: "camera.porch", Category: "camera"}, nil, "snapshot", nil, celsius, errNotSupported},
		{platform.Target{ID: "climate.hall", Category: "climate"}, nil, "set_temperature", map[string]any{"temperature": json.Number("2100")}, "", errTemperatureUnitUnknown},
	} {
		if _, err := PlanFor(tc.target, tc.caps, tc.action, tc.params, tc.unit, due); !errors.Is(err, tc.want) {
			t.Errorf("PlanFor(%s %v) = %v, want %v", tc.action, tc.params, err, tc.want)
		}
	}
}

// send reads the clock once: a command whose deadline has passed at that reading takes
// the not-sent path (Dispatch, ha_unavailable), never the invalid-command one, even where
// platform.CheckCommand would refuse it for its deadline.
func TestAnEndedCommandIsNotCheckedAsInvalid(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	valid := platform.Command{ID: "cmd_1", Target: platform.Target{ID: "light.kitchen", Category: "light"}, Action: "turn_on"}
	for name, tc := range map[string]struct {
		c       platform.Command
		invalid bool
	}{
		"ended at now":          {withDeadline(valid, now), false},
		"ended before now":      {withDeadline(valid, now.Add(-time.Second)), false},
		"ended, wrong category": {withDeadline(withCategory(valid, "toaster"), now), false},
		"running":               {withDeadline(valid, now.Add(time.Second)), false},
		"running, wrong":        {withDeadline(withCategory(valid, "toaster"), now.Add(time.Second)), true},
	} {
		if err := checkUnlessEnded(tc.c, now); (err != nil) != tc.invalid {
			t.Errorf("%s: checkUnlessEnded = %v", name, err)
		}
	}
	if platform.CheckCommand(withDeadline(valid, now), coreVocabulary{}, now) == nil {
		t.Error("CheckCommand accepts a command that ended at now; the test no longer shows the race")
	}
}

func withDeadline(c platform.Command, deadline time.Time) platform.Command {
	c.Deadline = deadline
	return c
}

func withCategory(c platform.Command, category string) platform.Command {
	c.Target.Category = category
	return c
}

// New sets its default logger before it lowers a CallTimeout above the horizon.
func TestTheCallTimeoutIsLoweredWithoutALogger(t *testing.T) {
	g := New(Config{CallTimeout: platform.MaxCommandHorizon + time.Second})
	if g.cfg.CallTimeout != platform.MaxCommandHorizon {
		t.Errorf("CallTimeout %v, want %v", g.cfg.CallTimeout, platform.MaxCommandHorizon)
	}
}
