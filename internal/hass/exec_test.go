// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// recordingCaller records the service calls it gets and answers err.
type recordingCaller struct {
	mu        sync.Mutex
	calls     []ServiceCall
	err       error
	connected bool
	// ctxs are the deadlines of the contexts of the calls.
	deadlines []time.Time
}

func (r *recordingCaller) CallService(ctx context.Context, call ServiceCall) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := checkServiceCall(call); err != nil {
		return err
	}
	call.Data = maps.Clone(call.Data)
	r.calls = append(r.calls, call)
	d, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, d)
	return r.err
}

func (r *recordingCaller) Connected() bool { return r.connected }

func (r *recordingCaller) recorded() []ServiceCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ServiceCall(nil), r.calls...)
}

// resourceMap is a directory: category and identity by entity ID.
type resourceMap map[string][2]string

func (m resourceMap) Resource(id string) (string, string, bool) {
	r, ok := m[id]
	return r[0], r[1], ok
}

// Modes says nothing: the entities of resourceMap report no modes.
func (m resourceMap) Modes(string, string) []string { return nil }

// withModes is a directory whose entities report the modes of set_mode.
type withModes struct {
	resourceMap
	modes map[string][]string
}

func (w withModes) Modes(id, action string) []string {
	if action != "set_mode" {
		return nil
	}
	return w.modes[id]
}

// execResources are the entities of the executor tests.
var execResources = resourceMap{
	"light.kitchen": {"light", "reg-kitchen"}, "switch.pump": {"switch", ""}, "climate.hall": {"climate", "reg-hall"},
	"cover.blinds": {"cover", ""}, "cover.garage": {"gate", "reg-garage"}, "lock.front": {"lock", "reg-lock"},
	"alarm_control_panel.home": {"alarm", ""}, "media_player.radio": {"media", ""}, "scene.evening": {"scene", ""},
	"script.wake": {"script", ""}, "camera.porch": {"camera", ""}, "number.wallbox": {"other", ""},
}

func newTestExecutor(unit string) (*Executor, *recordingCaller) {
	caller := &recordingCaller{connected: true}
	return NewExecutor(ExecutorConfig{Calls: caller, Resources: execResources, TemperatureUnit: func() string { return unit }}), caller
}

// cmd is a command on id as the directory has it, with params.
func cmd(id, action string, params map[string]platform.Value) platform.Command {
	r := execResources[id]
	return platform.Command{ID: "cmd-1", Target: platform.Target{ID: id, Category: r[0], Identity: r[1]}, Action: action,
		Params: params, Deadline: time.Now().Add(time.Minute)}
}

func cnum(n float64) platform.Value { return platform.Value{Kind: platform.KindNumber, Number: n} }
func ctxt(s string) platform.Value  { return platform.Value{Kind: platform.KindText, Text: s} }

// Every action of the allowlist becomes the service call the core made before commands
// (#238 step 3): whole numbers as int, hundredths as float64, no data as {} and arming
// with the mode in the service and no data.
func TestTheExecutorMapsEveryAction(t *testing.T) {
	none := map[string]any{}
	tests := []struct {
		name    string
		unit    string
		command platform.Command
		want    ServiceCall
	}{
		{"light on", "", cmd("light.kitchen", "turn_on", nil), ServiceCall{"light", "turn_on", "light.kitchen", none}},
		{"light off", "", cmd("light.kitchen", "turn_off", map[string]platform.Value{}), ServiceCall{"light", "turn_off", "light.kitchen", none}},
		{"light set", "", cmd("light.kitchen", "set", map[string]platform.Value{"brightness": cnum(40), "color_temp_kelvin": cnum(2700)}),
			ServiceCall{"light", "turn_on", "light.kitchen", map[string]any{"brightness_pct": 40, "color_temp_kelvin": 2700}}},
		{"switch on", "", cmd("switch.pump", "turn_on", nil), ServiceCall{"switch", "turn_on", "switch.pump", none}},
		{"switch off", "", cmd("switch.pump", "turn_off", nil), ServiceCall{"switch", "turn_off", "switch.pump", none}},
		{"setpoint", "°C", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature": cnum(2150)}),
			ServiceCall{"climate", "set_temperature", "climate.hall", map[string]any{"temperature": 21.5}}},
		{"a negative setpoint", "°C", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature": cnum(-1999)}),
			ServiceCall{"climate", "set_temperature", "climate.hall", map[string]any{"temperature": -19.99}}},
		{"range", "°C", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_low": cnum(1800), "temperature_high": cnum(2233)}),
			ServiceCall{"climate", "set_temperature", "climate.hall", map[string]any{"target_temp_low": 18.0, "target_temp_high": 22.33}}},
		{"setpoint in Fahrenheit", "°F", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_f": cnum(7050)}),
			ServiceCall{"climate", "set_temperature", "climate.hall", map[string]any{"temperature": 70.5}}},
		{"range in Fahrenheit", "°F", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_low_f": cnum(6400), "temperature_high_f": cnum(7201)}),
			ServiceCall{"climate", "set_temperature", "climate.hall", map[string]any{"target_temp_low": 64.0, "target_temp_high": 72.01}}},
		{"mode", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("auto")}),
			ServiceCall{"climate", "set_hvac_mode", "climate.hall", map[string]any{"hvac_mode": "auto"}}},
		{"cover open", "", cmd("cover.blinds", "open", nil), ServiceCall{"cover", "open_cover", "cover.blinds", none}},
		{"cover close", "", cmd("cover.blinds", "close", nil), ServiceCall{"cover", "close_cover", "cover.blinds", none}},
		{"cover stop", "", cmd("cover.blinds", "stop", nil), ServiceCall{"cover", "stop_cover", "cover.blinds", none}},
		{"cover position", "", cmd("cover.blinds", "set_position", map[string]platform.Value{"position": cnum(0)}),
			ServiceCall{"cover", "set_cover_position", "cover.blinds", map[string]any{"position": 0}}},
		{"gate open", "", cmd("cover.garage", "open", nil), ServiceCall{"cover", "open_cover", "cover.garage", none}},
		{"gate close", "", cmd("cover.garage", "close", nil), ServiceCall{"cover", "close_cover", "cover.garage", none}},
		{"lock", "", cmd("lock.front", "lock", nil), ServiceCall{"lock", "lock", "lock.front", none}},
		{"unlock", "", cmd("lock.front", "unlock", nil), ServiceCall{"lock", "unlock", "lock.front", none}},
		{"lock open", "", cmd("lock.front", "open", nil), ServiceCall{"lock", "open", "lock.front", none}},
		{"arm", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("custom_bypass")}),
			ServiceCall{"alarm_control_panel", "alarm_arm_custom_bypass", "alarm_control_panel.home", nil}},
		{"disarm", "", cmd("alarm_control_panel.home", "disarm", nil), ServiceCall{"alarm_control_panel", "alarm_disarm", "alarm_control_panel.home", none}},
		{"media on", "", cmd("media_player.radio", "turn_on", nil), ServiceCall{"media_player", "turn_on", "media_player.radio", none}},
		{"media off", "", cmd("media_player.radio", "turn_off", nil), ServiceCall{"media_player", "turn_off", "media_player.radio", none}},
		{"play", "", cmd("media_player.radio", "play", nil), ServiceCall{"media_player", "media_play", "media_player.radio", none}},
		{"pause", "", cmd("media_player.radio", "pause", nil), ServiceCall{"media_player", "media_pause", "media_player.radio", none}},
		{"volume", "", cmd("media_player.radio", "set_volume", map[string]platform.Value{"volume": cnum(33)}),
			ServiceCall{"media_player", "volume_set", "media_player.radio", map[string]any{"volume_level": 0.33}}},
		{"scene", "", cmd("scene.evening", "activate", nil), ServiceCall{"scene", "turn_on", "scene.evening", none}},
		{"script", "", cmd("script.wake", "run", nil), ServiceCall{"script", "turn_on", "script.wake", none}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, caller := newTestExecutor(tc.unit)
			if r := e.Execute(context.Background(), tc.command); r != (platform.Result{Outcome: platform.OutcomeDone}) {
				t.Fatalf("Execute = %+v", r)
			}
			calls := caller.recorded()
			if len(calls) != 1 || !reflect.DeepEqual(calls[0], tc.want) {
				t.Errorf("calls %#v\nwant %#v", calls, tc.want)
			}
			if d := caller.deadlines[0]; !d.Equal(tc.command.Deadline) {
				t.Errorf("deadline %v, want the command's %v", d, tc.command.Deadline)
			}
		})
	}
}

// The executor only narrows: what it does not allow, what does not fit its directory and
// a parameter it does not know is refused by the adapter, and nothing is sent.
func TestTheExecutorRefusesWhatItDoesNotAllow(t *testing.T) {
	with := func(c platform.Command, edit func(*platform.Command)) platform.Command {
		edit(&c)
		return c
	}
	tests := []struct {
		name    string
		unit    string
		command platform.Command
		detail  string
	}{
		{"camera snapshot", "", cmd("camera.porch", "snapshot", nil), detailNotAllowed},
		{"other set", "", cmd("number.wallbox", "set", nil), detailNotAllowed},
		{"read", "", cmd("light.kitchen", "read", nil), detailNotAllowed},
		{"unknown category", "", with(cmd("light.kitchen", "turn_on", nil), func(c *platform.Command) { c.Target.Category = "toaster" }), detailNotAllowed},
		{"action of another category", "", cmd("light.kitchen", "unlock", nil), detailNotAllowed},
		{"lock as a light", "", with(cmd("lock.front", "turn_on", nil), func(c *platform.Command) { c.Target.Category = "light" }), detailWrongDomain},
		{"switch as a light", "", with(cmd("switch.pump", "turn_on", nil), func(c *platform.Command) { c.Target.Category = "light" }), detailWrongDomain},
		{"a cover as a lock", "", with(cmd("cover.garage", "open", nil), func(c *platform.Command) { c.Target.Category = "lock" }), detailWrongDomain},
		{"an ID without domain", "", with(cmd("light.kitchen", "turn_on", nil), func(c *platform.Command) { c.Target.ID = "kitchen" }), detailWrongDomain},
		{"unknown entity", "", with(cmd("light.kitchen", "turn_on", nil), func(c *platform.Command) { c.Target.ID = "light.cellar" }), detailUnknown},
		{"category changed", "", with(cmd("cover.garage", "open", nil), func(c *platform.Command) { c.Target.Category = "cover" }), detailCategory},
		{"another identity", "", with(cmd("light.kitchen", "turn_on", nil), func(c *platform.Command) { c.Target.Identity = "reg-other" }), detailIdentity},
		{"identity where it has none", "", with(cmd("switch.pump", "turn_on", nil), func(c *platform.Command) { c.Target.Identity = "reg-pump" }), detailIdentity},
		{"no identity where it has one", "", with(cmd("light.kitchen", "turn_on", nil), func(c *platform.Command) { c.Target.Identity = "" }), detailIdentity},
		{"a parameter it does not take", "", cmd("light.kitchen", "turn_on", map[string]platform.Value{"brightness": cnum(1)}), detailParam},
		{"an agent's name", "", cmd("light.kitchen", "set", map[string]platform.Value{"brightness_pct": cnum(1)}), detailParam},
		{"a hue it does not send", "", cmd("light.kitchen", "set", map[string]platform.Value{"hue": cnum(1)}), detailParam},
		{"a number as text", "", cmd("light.kitchen", "set", map[string]platform.Value{"brightness": ctxt("1")}), detailParam},
		{"a mode as a number", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": cnum(1)}), detailParam},
		{"a bool", "", cmd("media_player.radio", "set_volume", map[string]platform.Value{"volume": {Kind: platform.KindBool, Bool: true}}), detailParam},
		{"Fahrenheit in Celsius", "°C", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_f": cnum(7000)}), detailUnit},
		{"Fahrenheit, unit unknown", "", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_low_f": cnum(7000)}), detailUnit},
		{"Celsius in Fahrenheit", "°F", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_high": cnum(2000)}), detailUnit},
		// A Celsius parameter goes only to a household that uses exactly °C.
		{"Celsius, unit unknown", "", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature": cnum(2000)}), detailUnit},
		{"Celsius in kelvin", "K", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_low": cnum(2000)}), detailUnit},
		{"Celsius in an unknown unit", "°Ré", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature": cnum(2000)}), detailUnit},
		{"Celsius in lower case", "°c", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature": cnum(2000)}), detailUnit},
		{"Fahrenheit in kelvin", "K", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_f": cnum(7000)}), detailUnit},
		{"Fahrenheit with a space", "°F ", cmd("climate.hall", "set_temperature", map[string]platform.Value{"temperature_high_f": cnum(7000)}), detailUnit},
		{"arm without a mode", "", cmd("alarm_control_panel.home", "arm", nil), detailNoMode},
		{"arm with an empty mode", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("")}), detailText},
		{"arm with a mode that is no service", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("everything")}), detailText},
		{"arm with a state for a mode", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("armed_home")}), detailText},
		{"arm with control characters", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("home\n\x00")}), detailText},
		{"arm with a mode in capitals", "", cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("HOME")}), detailText},
		{"an HVAC mode it does not know", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("eco")}), detailText},
		{"Home Assistant's name heat_cool", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("heat_cool")}), detailText},
		{"emergency_heat: no HVAC mode", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("emergency_heat")}), detailText},
		{"precooling: no HVAC mode", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("precooling")}), detailText},
		{"sleep: no HVAC mode", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("sleep")}), detailText},
		{"an empty HVAC mode", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("")}), detailText},
		{"an HVAC mode with control characters", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("heat\r\n\x1b[0m")}), detailText},
		{"an HVAC mode with a space", "", cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt(" heat")}), detailText},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, caller := newTestExecutor(tc.unit)
			want := platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: tc.detail}
			if r := e.Execute(context.Background(), tc.command); r != want {
				t.Errorf("Execute = %+v\nwant %+v", r, want)
			}
			if calls := caller.recorded(); len(calls) != 0 {
				t.Errorf("sent %v", calls)
			}
		})
	}
}

// Every HVAC mode and every mode of arming on the adapter's allowlists is sent as given, on
// an entity that reports no modes.
func TestTheExecutorSendsEveryAllowedMode(t *testing.T) {
	for _, mode := range []string{"off", "heat", "cool", "auto", "dry", "fan_only"} {
		e, caller := newTestExecutor("")
		want := ServiceCall{"climate", "set_hvac_mode", "climate.hall", map[string]any{"hvac_mode": mode}}
		r := e.Execute(context.Background(), cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt(mode)}))
		if calls := caller.recorded(); r.Outcome != platform.OutcomeDone || len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
			t.Errorf("HVAC mode %s: %+v, sent %v", mode, r, calls)
		}
	}
	for _, mode := range []string{"home", "away", "night", "vacation", "custom_bypass"} {
		e, caller := newTestExecutor("")
		want := ServiceCall{"alarm_control_panel", "alarm_arm_" + mode, "alarm_control_panel.home", nil}
		r := e.Execute(context.Background(), cmd("alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt(mode)}))
		if calls := caller.recorded(); r.Outcome != platform.OutcomeDone || len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
			t.Errorf("arming %s: %+v, sent %v", mode, r, calls)
		}
	}
}

// The vocabulary's auto is Home Assistant's heat_cool on an entity that offers heat_cool,
// else auto (S4-F2); every other mode keeps its name. An entity that offers both is set to
// heat_cool: Home Assistant's auto cannot be chosen until spec#263 is decided.
func TestTheExecutorMapsAutoByTheEntitysModes(t *testing.T) {
	tests := []struct {
		name  string
		modes []string
		mode  string
		want  string
	}{
		{"heat_cool offered", []string{"off", "heat_cool"}, "auto", "heat_cool"},
		{"auto offered", []string{"off", "auto"}, "auto", "auto"},
		{"both offered", []string{"auto", "heat_cool", "heat"}, "auto", "heat_cool"},
		{"neither offered: Home Assistant decides", []string{"heat"}, "auto", "auto"},
		{"modes unknown", nil, "auto", "auto"},
		{"another mode on an entity with heat_cool", []string{"heat_cool", "heat"}, "heat", "heat"},
		{"off on an entity with heat_cool", []string{"heat_cool"}, "off", "off"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			caller := &recordingCaller{connected: true}
			e := NewExecutor(ExecutorConfig{Calls: caller,
				Resources: withModes{execResources, map[string][]string{"climate.hall": tc.modes}}})
			r := e.Execute(context.Background(), cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt(tc.mode)}))
			want := ServiceCall{"climate", "set_hvac_mode", "climate.hall", map[string]any{"hvac_mode": tc.want}}
			if calls := caller.recorded(); r.Outcome != platform.OutcomeDone || len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
				t.Errorf("%+v, sent %v, want %v", r, calls, want)
			}
		})
	}
}

// The modes of another entity or another action do not count, in both directions: auto on
// climate.hall that offers auto stays auto while heat_cool is reported for every other
// entity and action, and auto on climate.hall that offers heat_cool is heat_cool while
// every other entity and action reports auto only. A lookup that ignored the entity or the
// action would send the other mode.
func TestTheExecutorTakesTheModesOfTheEntityAndAction(t *testing.T) {
	tests := []struct {
		name          string
		target, other []string
		want          string
	}{
		{"the entity offers auto, all others heat_cool", []string{"auto", "heat"}, []string{"heat_cool"}, "auto"},
		{"the entity offers heat_cool, all others auto", []string{"heat_cool", "heat"}, []string{"auto"}, "heat_cool"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			caller := &recordingCaller{connected: true}
			e := NewExecutor(ExecutorConfig{Calls: caller, Resources: otherModes{execResources, tc.target, tc.other}})
			r := e.Execute(context.Background(), cmd("climate.hall", "set_mode", map[string]platform.Value{"mode": ctxt("auto")}))
			want := ServiceCall{"climate", "set_hvac_mode", "climate.hall", map[string]any{"hvac_mode": tc.want}}
			if calls := caller.recorded(); r.Outcome != platform.OutcomeDone || len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
				t.Errorf("%+v, sent %v, want %v", r, calls, want)
			}
		})
	}
}

// otherModes reports target for set_mode of climate.hall, and other for every other action
// and every other entity.
type otherModes struct {
	resourceMap
	target, other []string
}

func (o otherModes) Modes(id, action string) []string {
	if id == "climate.hall" && action == "set_mode" {
		return o.target
	}
	return o.other
}

// A command whose context or deadline ended is not sent.
func TestTheExecutorSendsNothingAfterTheEnd(t *testing.T) {
	e, caller := newTestExecutor("")
	late := cmd("light.kitchen", "turn_on", nil)
	late.Deadline = time.Now().Add(-time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, run := range map[string]func() platform.Result{
		"deadline passed": func() platform.Result { return e.Execute(context.Background(), late) },
		"ctx ended":       func() platform.Result { return e.Execute(ctx, cmd("light.kitchen", "turn_on", nil)) },
	} {
		if r := run(); r != (platform.Result{Outcome: platform.OutcomeNotSent, Detail: detailEnded}) {
			t.Errorf("%s: Execute = %+v", name, r)
		}
	}
	if calls := caller.recorded(); len(calls) != 0 {
		t.Errorf("sent %v", calls)
	}
}

func TestTheExecutorTellsTheConnection(t *testing.T) {
	e, caller := newTestExecutor("")
	if !e.Connected() {
		t.Error("not connected")
	}
	caller.connected = false
	if e.Connected() {
		t.Error("connected")
	}
}

// The errors of the client mapped to outcomes, so that the core records exactly what it
// recorded before commands (#238 step 3, S3-F4): oldFailure and oldSentBy are the core's
// reading of the error then (callFailure, sentBy; gaveUp with the agent's context still
// open), coreReading the core's reading of an outcome now (gateway.go, failureOf).
func TestTheClientsErrorsBecomeOutcomes(t *testing.T) {
	errs := map[string]error{
		"disconnected":         ErrDisconnected,
		"deadline":             context.DeadlineExceeded,
		"cancelled":            context.Canceled,
		"answer lost":          fmt.Errorf("%w: %w", ErrOutcomeUnknown, ErrDisconnected),
		"no answer by the end": fmt.Errorf("%w: %w", ErrOutcomeUnknown, context.DeadlineExceeded),
		"write failed":         fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrDisconnected, errors.New("broken pipe")),
		"not allowed":          fmt.Errorf("%w: service light.restart", ErrCommandNotAllowed),
		"not encodable":        fmt.Errorf("%w: call_service: json: unsupported value: NaN", ErrNotEncodable),
		"refused":              &CommandError{Code: "home_assistant_error", Message: "secret detail"},
		"refused, wrapped":     fmt.Errorf("x: %w", &CommandError{Code: "not_found"}),
		"protocol":             ErrProtocol,
		"something else":       errors.New("boom"),
	}
	for name, err := range errs {
		t.Run(name, func(t *testing.T) {
			r := outcomeOf(err)
			code, sent := coreReading(r.Outcome)
			if oldCode := oldFailure(err); code != oldCode || sent != oldSentBy(err, oldCode) {
				t.Errorf("outcome %s = %s, sent %v; before commands %s, sent %v", r.Outcome, code, sent, oldCode, oldSentBy(err, oldCode))
			}
			if r.Detail == "" || r.Outcome == platform.OutcomeRefusedByPlatform && name == "refused" && r.Detail != "home assistant: command failed: home_assistant_error" {
				t.Errorf("detail %q", r.Detail)
			}
		})
	}
	if r := outcomeOf(nil); r != (platform.Result{Outcome: platform.OutcomeDone}) {
		t.Errorf("nil = %+v", r)
	}
	// The text of an error that could not be encoded may quote the value: not in the detail.
	if r := outcomeOf(errs["not encodable"]); r.Detail != detailClientRefuse+ErrNotEncodable.Error() {
		t.Errorf("not encodable: %q", r.Detail)
	}
}

// oldFailure is the core's callFailure before commands.
func oldFailure(err error) string {
	switch {
	case errors.Is(err, ErrOutcomeUnknown):
		return "outcome_unknown"
	case errors.Is(err, ErrDisconnected), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "ha_unavailable"
	}
	return "ha_error"
}

// oldSentBy is the core's sentBy before commands.
func oldSentBy(err error, code string) bool {
	return code != "ha_unavailable" && !errors.Is(err, ErrCommandNotAllowed) && !errors.Is(err, ErrNotEncodable)
}

// coreReading is how the core records an outcome, with the agent's context still open.
func coreReading(o platform.Outcome) (code string, sent bool) {
	switch o {
	case platform.OutcomeNotSent:
		return "ha_unavailable", false
	case platform.OutcomeRefusedByAdapter:
		return "ha_error", false
	case platform.OutcomeRefusedByPlatform:
		return "ha_error", true
	case platform.OutcomeUnknown:
		return "outcome_unknown", true
	}
	return "", true
}

// Through the client to Home Assistant: the message on the wire is the call_service the
// core sent before commands.
func TestTheExecutorCallsHomeAssistant(t *testing.T) {
	f := newFakeHA(t)
	got := make(chan fakeMsg, 1)
	f.handle("call_service", func(m fakeMsg) (any, *CommandError) {
		got <- m
		return map[string]any{"context": map[string]any{"id": "c1"}}, nil
	})
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	e := NewExecutor(ExecutorConfig{Calls: c, Resources: execResources})
	if !e.Connected() {
		t.Fatal("not connected")
	}
	r := e.Execute(context.Background(), cmd("media_player.radio", "set_volume", map[string]platform.Value{"volume": cnum(33)}))
	if r.Outcome != platform.OutcomeDone {
		t.Fatalf("Execute = %+v", r)
	}
	m := <-got
	target, _ := m["target"].(map[string]any)
	data, _ := m["service_data"].(map[string]any)
	if m["domain"] != "media_player" || m["service"] != "volume_set" || target["entity_id"] != "media_player.radio" ||
		len(data) != 1 || data["volume_level"] != 0.33 {
		t.Errorf("call_service message = %v", m)
	}
	f.handle("call_service", func(fakeMsg) (any, *CommandError) {
		return nil, &CommandError{Code: "home_assistant_error", Message: "Entity is unavailable"}
	})
	r = e.Execute(context.Background(), cmd("light.kitchen", "turn_on", nil))
	if r != (platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "home assistant: command failed: home_assistant_error"}) {
		t.Errorf("refused: %+v", r)
	}
}
