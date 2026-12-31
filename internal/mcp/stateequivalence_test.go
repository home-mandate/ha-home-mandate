// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The equivalence of #238 step 2b: for every category, action and form of a call, the
// core on the state an adapter sends (through platform.CheckStates) answers as the oracle
// (stateoracle_test.go) on the state of Home Assistant it stands for (oldStateOf). That the
// Home Assistant adapter makes the one of the other its own tests prove. differences lists
// where they part.
func differences(sent testDevice, values []float64) []string {
	dev, sent := oldStateOf(sent)
	now := sent.device()
	var out []string
	oldState, oldAttrs := oldReadInVocabulary(dev, testUnit)
	newState, newAttrs := readView(now)
	if oldState != newState || mustJSON(oldAttrs) != mustJSON(newAttrs) {
		out = append(out, fmt.Sprintf("read: %q %s, want %q %s", newState, mustJSON(newAttrs), oldState, mustJSON(oldAttrs)))
	}
	if got, want := shownState(dev.Category, deviceState(now)), oldShownState(dev.Category, dev.State); got != want {
		out = append(out, fmt.Sprintf("shown state: %q, want %q", got, want))
	}
	if got, want := actionsItCanDo(dev.Category, now.Caps), oldActionsItCanDo(dev.Category, dev.Attributes); !slices.Equal(got, want) {
		out = append(out, fmt.Sprintf("actions: %v, want %v", got, want))
	}
	for _, action := range actionsOf(dev.Category) {
		if got, want := canDoSome(dev.Category, action, now.Caps), oldCanDoSome(dev.Category, action, dev.Attributes); got != want {
			out = append(out, fmt.Sprintf("%s: can do some = %v, want %v", action, got, want))
		}
		// The forms by the vocabulary's names (testUnit is °C).
		want := strings.ReplaceAll(oldSupportedForm(dev.Category, action, dev.Attributes), "target_temp_", "temperature_")
		if got := supportedForm(dev.Category, action, now.Caps, testUnit); got != want {
			out = append(out, fmt.Sprintf("%s: supported form = %q, want %q", action, got, want))
		}
		for _, call := range callForms(dev, action, values) {
			out = append(out, callDifferences(dev, now, action, call)...)
		}
	}
	return out
}

// callDifferences compares what the core decides about one call: whether the entity can
// carry it out, and the state check at the execution from each state recorded.
func callDifferences(dev oldDevice, now catalog.Device, action string, call oldServiceCall) []string {
	var out []string
	p, ok := planned(dev.Category, action, call)
	if !ok {
		return nil // a value no request of the vocabulary has (a fraction of a step)
	}
	canDoAlike, reachedAlike := autoAlike(dev, call)
	if got, want := canDo(dev.Category, action, p, now.Caps), oldCanDo(dev.Category, action, call, dev.Attributes); got != want && canDoAlike {
		out = append(out, fmt.Sprintf("%s %v: can do = %v, want %v", action, call, got, want))
	}
	if got, want := hasStateCheck(dev.Category, action, p), oldHasStateCheck(dev.Category, action, call); got != want {
		out = append(out, fmt.Sprintf("%s %v: has a state check = %v, want %v", action, call, got, want))
	}
	if got, want := reachedNow(dev.Category, action, p, now), oldReachedNow(dev.Category, action, call, dev); got != want && reachedAlike {
		out = append(out, fmt.Sprintf("%s %v: reached now = %v, want %v", action, call, got, want))
	}
	for _, recorded := range recordedStates(dev) {
		if got, want := stateCheck(dev.Category, action, p, recorded, now, true), oldStateCheck(dev.Category, action, call, recorded, dev, true); got != want && reachedAlike {
			out = append(out, fmt.Sprintf("%s %v from %q: state check = %q, want %q", action, call, recorded, got, want))
		}
	}
	return out
}

// recordedStates are the states a request may have recorded: none, the one the device is
// in now and the known states of its category.
func recordedStates(dev oldDevice) []string {
	return append([]string{"", oldShownState(dev.Category, dev.State)}, oldKnownStates[dev.Category]...)
}

// callForms are the calls of action the agent could make before #238 step 4
// (oldVocabulary), with the values of the attributes of dev and values as numbers.
func callForms(dev oldDevice, action string, values []float64) []oldServiceCall {
	spec := oldVocabulary[dev.Category][action]
	if action == "read" || spec.service == "" {
		return []oldServiceCall{{}}
	}
	for _, v := range dev.Attributes {
		if n, ok := oldNumber(v); ok {
			values = append(values, n)
		}
	}
	values = append(values, 0, 21.5, 50, 100)
	var out []oldServiceCall
	with := func(data map[string]any) { out = append(out, oldServiceCall{Data: data}) }
	switch {
	case dev.Category == "alarm" && action == "arm":
		for _, m := range oldArmModes {
			out = append(out, oldServiceCall{Service: "alarm_arm_" + m})
		}
	case dev.Category == "climate" && action == "set_mode":
		for _, m := range spec.params["hvac_mode"].values {
			with(map[string]any{"hvac_mode": m})
		}
	case len(spec.params) == 0:
		with(nil)
	default:
		for _, v := range values {
			for _, data := range []map[string]any{
				{"brightness_pct": v}, {"color_temp_kelvin": v}, {"brightness_pct": v, "color_temp_kelvin": v},
				{"temperature": v}, {"target_temp_low": v, "target_temp_high": v}, {"target_temp_low": v, "target_temp_high": v + 1},
				{"target_temp_low": v - 1, "target_temp_high": v}, {"position": v}, {"volume_level": v},
			} {
				if keysIn(data, spec.params) {
					with(data)
				}
			}
		}
	}
	return out
}

// keysIn tells whether every key of data is a parameter of the action.
func keysIn(data map[string]any, params map[string]oldParam) bool {
	for k := range data {
		if _, ok := params[k]; !ok {
			return false
		}
	}
	return true
}

// Devices of every category as the Home Assistant adapter reports them, with what they can
// do, their modes and values; the edge cases of the oracle included.
var equivalenceDevices = []testDevice{
	{EntityID: "light.kitchen", Category: "light", State: "on", Name: "Küche", Readings: readings{"brightness": 50.19607843137255, "color_mode": "color_temp", "color_temp_kelvin": 3000}, Caps: can("read", "set:color_temp,hs", "turn_off", "turn_on")},
	{EntityID: "light.onoff", Category: "light", State: "off", Readings: readings{"brightness": nil}, Caps: can("read", "set:onoff", "turn_off", "turn_on")},
	{EntityID: "light.dimmer", Category: "light", State: "on", Caps: can("read", "set:brightness", "turn_off", "turn_on")},
	{EntityID: "light.bare", Category: "light", State: "on"},
	{EntityID: "light.features", Category: "light", State: "on", Caps: can("read", "set", "turn_off", "turn_on")},
	{EntityID: "light.empty", Category: "light", State: "on", Caps: can("read", "set:", "turn_off", "turn_on")},
	{EntityID: "light.gone", Category: "light", State: "unavailable"},
	{EntityID: "light.unknown", Category: "light", State: "unknown", Caps: can("read", "set:hs", "turn_off", "turn_on")},
	{EntityID: "switch.pump", Category: "switch", State: "on"},
	{EntityID: "switch.relay", Category: "switch", State: "off", Assumed: true},
	{EntityID: "climate.living", Category: "climate", State: "heat", Readings: readings{"action": "heating", "current_temperature": 20.5, "max_setpoint": 35, "min_setpoint": 7, "setpoint": 21.5}, Caps: can("read", "set_mode:off,heat", "set_temperature:setpoint")},
	{EntityID: "climate.range", Category: "climate", State: "heat_cool", Readings: readings{"setpoint_high": 22, "setpoint_low": 18}, Caps: can("read", "set_mode:off,heat_cool,auto", "set_temperature:setpoint_range")},
	{EntityID: "climate.both", Category: "climate", State: "auto", Readings: readings{"setpoint": 20, "setpoint_high": 22, "setpoint_low": 18}, Caps: can("read", "set_mode:auto", "set_temperature:setpoint,setpoint_range")},
	{EntityID: "climate.none", Category: "climate", State: "off", Caps: can("read", "set_mode:")},
	{EntityID: "climate.bare", Category: "climate", State: "cool", Readings: readings{"setpoint": nil}},
	{EntityID: "climate.modes", Category: "climate", State: "dry", Caps: can("read", "set_mode:dry,fan_only", "set_temperature")},
	{EntityID: "cover.garage", Category: "cover", State: "closed", Readings: readings{"position": 0}, Caps: can("close", "open", "read", "set_position", "stop")},
	{EntityID: "cover.half", Category: "cover", State: "open", Readings: readings{"position": 50}, Caps: can("close", "open", "read")},
	{EntityID: "cover.full", Category: "cover", State: "open", Readings: readings{"position": 100}},
	{EntityID: "cover.moving", Category: "cover", State: "opening"},
	{EntityID: "cover.gate", Category: "gate", State: "closing", Caps: can("close", "open", "read")},
	{EntityID: "lock.front", Category: "lock", State: "locked", Caps: can("lock", "read", "unlock")},
	{EntityID: "lock.back", Category: "lock", State: "jammed", Caps: can("lock", "open", "read", "unlock")},
	{EntityID: "lock.bare", Category: "lock", State: "unlocking"},
	{EntityID: "alarm_control_panel.home", Category: "alarm", State: "armed_night", Caps: can("arm:home,away,night,vacation,custom_bypass", "disarm", "read")},
	{EntityID: "alarm_control_panel.few", Category: "alarm", State: "disarmed", Caps: can("arm:vacation", "disarm", "read")},
	{EntityID: "alarm_control_panel.none", Category: "alarm", State: "pending", Caps: can("disarm", "read")},
	{EntityID: "alarm_control_panel.bare", Category: "alarm", State: "triggered"},
	{EntityID: "camera.door", Category: "camera", State: "idle", Readings: readings{"access_token": "secret", "entity_picture": "/api/x"}},
	{EntityID: "media_player.tv", Category: "media", State: "playing", Readings: readings{"muted": false, "volume": 50}, Caps: can("pause", "play", "read", "set_volume", "turn_off", "turn_on")},
	{EntityID: "media_player.radio", Category: "media", State: "off", Caps: can("pause", "play", "read")},
	{EntityID: "media_player.bare", Category: "media", State: "idle", Readings: readings{"volume": 100}},
	{EntityID: "sensor.outside", Category: "sensor", State: "12.5", StateUnit: "°C", Readings: readings{"class": "temperature"}},
	{EntityID: "sensor.door", Category: "sensor", State: "unavailable", StateUnit: "%"},
	{EntityID: "binary_sensor.window", Category: "sensor", State: "on", Readings: readings{"class": "window"}},
	{EntityID: "scene.evening", Category: "scene", State: "2026-10-10T12:00:00"},
	{EntityID: "script.morning", Category: "script", State: "off"},
	{EntityID: "number.wallbox", Category: "other", State: "16"},
	{EntityID: "input_boolean.guest", Category: "other", State: "on"},
	{EntityID: "device_tracker.phone", Category: "other", State: "home", Readings: readings{"latitude": 52.5}},
	{EntityID: "light.future", Category: "future", State: "on"},
	{EntityID: "lock.negative", Category: "lock", State: "locked"},
	{EntityID: "lock.fraction", Category: "lock", State: "locked"},
	{EntityID: "alarm_control_panel.huge", Category: "alarm", State: "disarmed"},
	{EntityID: "climate.unknown", Category: "climate", State: "unknown", Readings: readings{"setpoint": 20}, Caps: can("read", "set_mode:heat", "set_temperature")},
	{EntityID: "cover.assumed", Category: "cover", State: "closed", Assumed: true, Readings: readings{"position": nil}},
}

// Every device of the table is decided alike by the oracle and the core.
func TestStateEquivalence(t *testing.T) {
	for _, dev := range equivalenceDevices {
		t.Run(dev.EntityID, func(t *testing.T) {
			for _, d := range differences(dev, nil) {
				t.Error(d)
			}
		})
	}
}

// The categories an entity can fall in, for the fuzz target.
var equivalenceCategories = []string{"light", "switch", "climate", "cover", "gate", "lock", "alarm", "camera", "media",
	"sensor", "scene", "script", "other"}

// FuzzStateEquivalence decides any state of any device by the oracle and by the core, and
// wants the same answer: readings and caps are JSON as the platform contract writes caps and
// a reading's value (null: nobody knows it).
func FuzzStateEquivalence(f *testing.F) {
	for _, dev := range equivalenceDevices {
		values, err := json.Marshal(dev.Readings)
		if err != nil {
			f.Fatal(err)
		}
		caps, err := json.Marshal(dev.Caps)
		if err != nil {
			f.Fatal(err)
		}
		domain, _, _ := strings.Cut(dev.EntityID, ".")
		f.Add(uint8(slices.Index(equivalenceCategories, dev.Category)), domain, dev.State, dev.StateUnit, values, caps, 21.5)
	}
	f.Fuzz(func(t *testing.T, category uint8, domain, state, unit string, values, caps []byte, value float64) {
		dev := testDevice{EntityID: domain + ".fuzz", Category: equivalenceCategories[int(category)%len(equivalenceCategories)], State: state}
		if json.Unmarshal(values, &dev.Readings) != nil || json.Unmarshal(caps, &dev.Caps) != nil || !validDomain(domain) {
			return
		}
		if dev.Category == "sensor" {
			dev.StateUnit = unit
		}
		if !contractual(dev) {
			return // no state the core ever gets: the platform's checks drop it, or a part of it
		}
		dev.Caps = reportedCaps(dev.Category, dev.Caps)
		for _, d := range differences(dev, []float64{value}) {
			t.Error(d)
		}
	})
}

// validDomain tells whether domain is one Home Assistant gives an entity: lower-case
// letters, digits and underscores.
func validDomain(domain string) bool {
	if domain == "" || len(domain) > 64 {
		return false
	}
	return strings.Trim(domain, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// contractual tells whether the core gets dev as it is: every reading of the kind the
// contract gives it, every text and unit one a reading takes, every list of modes one the
// caps take. The readings no category has are the checks' to drop.
func contractual(dev testDevice) bool {
	if !textFits(dev.State) || dev.State == "" || len(dev.StateUnit) > platform.MaxUnitBytes || !textFits(dev.StateUnit) {
		return false
	}
	for name, v := range dev.Readings {
		kind, known := platform.ReadingKind(dev.Category, name)
		if name == "state" {
			return false // State has it
		}
		if !known || v == nil {
			continue
		}
		text, isText := v.(string)
		n, isNumber := v.(float64)
		_, isBool := v.(bool)
		switch {
		case kind == platform.KindText && (!isText || !textFits(text)), kind == platform.KindBool && !isBool:
			return false
		case kind == platform.KindNumber && (!isNumber || math.Abs(n) > math.MaxFloat64/1000):
			return false // beyond it, the old scale of a reading has no finite number
		}
	}
	for action, c := range dev.Caps {
		if !slices.Contains(actionsOf(dev.Category), action) || !modesFit(c.Modes) || c.Params != nil {
			return false
		}
	}
	return true
}

// textFits tells whether s is text a reading takes.
func textFits(s string) bool {
	return len(s) <= platform.MaxTextBytes && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// modesFit tells whether modes is a list the caps take as it is.
func modesFit(modes []string) bool {
	seen := map[string]bool{}
	for _, m := range modes {
		if seen[m] || m == "" || len(m) > platform.MaxTermLength || strings.ContainsFunc(m, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			return false
		}
		seen[m] = true
	}
	return len(modes) <= platform.MaxModes
}

// oldIsRange is isRange on the service call of the time before commands.
func oldIsRange(call oldServiceCall) bool {
	_, ok := call.Data["target_temp_low"]
	return ok
}

// planned is the call of the core for a service call of the time before commands: the
// same parameters by the vocabulary's names and in its steps (#238 step 4), and the mode
// of arming among them instead of in the service; false if a value is no whole step. It
// lets the frozen functions above judge the new ones.
func planned(category, action string, call oldServiceCall) (plannedCall, bool) {
	p := plannedCall{Category: category, Action: action, Unit: testUnit}
	if category == "alarm" && action == "arm" {
		p.Params = map[string]any{"mode": strings.TrimPrefix(call.Service, "alarm_arm_")}
		return p, true
	}
	if call.Data == nil {
		return p, true
	}
	p.Params = map[string]any{}
	for name, value := range call.Data {
		to, ok := vocabularyNames[name]
		if !ok {
			return plannedCall{}, false
		}
		if to.steps == 0 {
			mode, _ := value.(string)
			p.Params[to.name] = vocabularyMode(mode)
			continue
		}
		n, ok := exactSteps(value, to.steps)
		if !ok {
			return plannedCall{}, false
		}
		p.Params[to.name] = n
	}
	return p, true
}

// vocabularyNames are the names of the service data in a request of the vocabulary, in a
// household that uses degrees Celsius (testUnit), with the steps of one unit of the data;
// zero for the HVAC mode, which becomes a mode of the vocabulary.
var vocabularyNames = map[string]struct {
	name  string
	steps int64
}{
	"brightness_pct": {"brightness", 1}, "color_temp_kelvin": {"color_temp_kelvin", 1}, "temperature": {"temperature", 100},
	"target_temp_low": {"temperature_low", 100}, "target_temp_high": {"temperature_high", 100}, "position": {"position", 1},
	"volume_level": {"volume", 100}, "hvac_mode": {"mode", 0},
}

// autoAlike tells where the core must decide a set_mode call of Home Assistant's heat_cool
// or auto alike with the oracle: the vocabulary has one auto for both (S4-F2), so the core
// can do it where the entity offers either form, and has reached it in either state
// (TestAutoIsEitherForm pins that). Where the entity offers or is in the other form only,
// the two part on purpose; every other call is decided alike.
func autoAlike(dev oldDevice, call oldServiceCall) (canDoAlike, reachedAlike bool) {
	mode, _ := call.Data["hvac_mode"].(string)
	other := map[string]string{"heat_cool": "auto", "auto": "heat_cool"}[mode]
	if dev.Category != "climate" || other == "" {
		return true, true
	}
	modes, _ := dev.Attributes["hvac_modes"].([]any)
	return !slices.Contains(modes, any(other)), dev.State != other
}

// The round trip of what an agent sets: the platform reports the value of the command back
// as the reading of the parameter, and read shows what the agent sent, for every brightness,
// volume and position of the vocabulary. A brightness comes back in the nearest of the 255
// steps many lights have. That the Home Assistant adapter closes the circle, from the
// command to the reading, its own tests prove (TestWhatACommandSetsComesBackAsAReading).
func TestWhatAnAgentSetsItReadsBack(t *testing.T) {
	for p := int64(0); p <= 100; p++ {
		for _, tc := range []struct{ category, action, name string }{
			{"light", "set", "brightness"}, {"media", "set_volume", "volume"}, {"cover", "set_position", "position"},
		} {
			sent := sentValue(t, tc.category, tc.action, tc.name, p, celsius)
			back := []float64{sent}
			if tc.name == "brightness" {
				back = append(back, math.RoundToEven(sent*255/100)*100/255, math.Round(sent*255/100)*100/255)
			}
			for _, value := range back {
				_, attrs := readView(testDevice{EntityID: "x.x", Category: tc.category, State: "on", Readings: readings{tc.name: value}}.device())
				if attrs[tc.name] != p {
					t.Errorf("%s %d => %v => read %v", tc.name, p, value, attrs[tc.name])
				}
			}
		}
	}
}

// The round trip of temperatures in both units, over 7 to 35 degrees in steps of 0.05: the
// platform keeps the degrees of the command in the household's unit.
func TestWhatAnAgentSetsItReadsBackInEveryUnit(t *testing.T) {
	for _, unit := range []string{celsius, fahrenheit} {
		param := map[string]string{celsius: "temperature", fahrenheit: "temperature_f"}[unit]
		for p := int64(700); p <= 3500; p += 5 {
			sent := sentValue(t, "climate", "set_temperature", param, p, unit)
			_, attrs := readView(deviceIn(testDevice{EntityID: "climate.x", Category: "climate", State: "heat", Readings: readings{"setpoint": sent / 100}}, unit))
			if attrs[param] != p {
				t.Errorf("%s %d => %v => read %v", param, p, sent, attrs)
			}
		}
	}
}

// sentValue is the parameter name of the command the core makes of a request for action with
// name set to p, in a household of unit.
func sentValue(t *testing.T, category, action, name string, p int64, unit string) float64 {
	t.Helper()
	params, err := checkParams(category, action, vocabulary[category][action].params, map[string]any{name: float64(p)}, unit)
	if err != nil {
		t.Fatalf("%s %s %d: %v", action, name, p, err)
	}
	sent, err := commandParams(plannedCall{Category: category, Action: action, Params: params, Unit: unit})
	if err != nil {
		t.Fatalf("%s %s %d: %v", action, name, p, err)
	}
	return sent[name].Number
}
