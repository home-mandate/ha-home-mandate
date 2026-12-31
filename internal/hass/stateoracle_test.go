// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The adapter's half of the equivalence of #238 step 2b: what the core decided by the state
// of Home Assistant itself (main 7ecc359) it decides alike by the readings and caps the
// adapter makes of it. The core's half (internal/mcp, FuzzStateEquivalence) starts from the
// readings and caps; here every state of Home Assistant becomes the ones it takes for it. The
// old… functions are how the core read the attributes then: do not change them to make a
// test pass.

// oldNumber reads a numeric value as JSON or Home Assistant delivers it.
func oldNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// oldHas tells whether supported_features has bit; true when it is missing or no whole
// number, which tells nothing.
func oldHas(attrs map[string]any, bit uint64) bool {
	n, ok := oldNumber(attrs["supported_features"])
	if !ok || n < 0 || n > math.MaxUint32 || n != math.Trunc(n) {
		return true
	}
	return uint64(n)&bit != 0
}

// oldFeatures are the features an action needs, per category, and those of the forms of
// set_temperature and of the modes of arm ("action:mode"): the values of Home Assistant's
// LockEntityFeature, CoverEntityFeature, ClimateEntityFeature, MediaPlayerEntityFeature and
// AlarmControlPanelEntityFeature.
var oldFeatures = map[string]map[string]uint64{
	"lock":    {"open": 1},
	"cover":   {"open": 1, "close": 2, "set_position": 4, "stop": 8},
	"gate":    {"open": 1, "close": 2},
	"media":   {"pause": 1, "set_volume": 4, "turn_on": 128, "turn_off": 256, "play": 16384},
	"climate": {"set_temperature:setpoint": 1, "set_temperature:setpoint_range": 2},
	"alarm":   {"arm:home": 1, "arm:away": 2, "arm:night": 4, "arm:custom_bypass": 16, "arm:vacation": 32},
}

// oldModeLists are the attributes with the modes of an action.
var oldModeLists = map[string]struct{ action, attribute string }{
	"light": {"set", "supported_color_modes"}, "climate": {"set_mode", "hvac_modes"},
}

// oldReadings are the attributes of Home Assistant the core showed or compared, by the
// reading that stands for each, with the size of the attribute's unit in the reading's.
var oldReadings = map[string]map[string]struct {
	attribute string
	percent   func(float64) float64
}{
	"light": {"brightness": {"brightness", func(n float64) float64 { return n * 100 / 255 }}, "color_mode": {attribute: "color_mode"},
		"color_temp_kelvin": {attribute: "color_temp_kelvin"}},
	"climate": {"action": {attribute: "hvac_action"}, "current_temperature": {attribute: "current_temperature"},
		"setpoint": {attribute: "temperature"}, "setpoint_low": {attribute: "target_temp_low"}, "setpoint_high": {attribute: "target_temp_high"},
		"min_setpoint": {attribute: "min_temp"}, "max_setpoint": {attribute: "max_temp"}},
	"cover": {"position": {attribute: "current_position"}},
	"gate":  {"position": {attribute: "current_position"}},
	"media": {"volume": {"volume_level", func(n float64) float64 { return n * 100 }}, "muted": {attribute: "is_volume_muted"}},
}

// oldReading is the attribute that stands for the reading name of category, as the reading
// the core takes for it; none for a value of another JSON type or beyond a float64.
func oldReading(category, name string, attrs map[string]any) (platform.Reading, bool) {
	from := oldReadings[category][name]
	v, present := attrs[from.attribute]
	if !present {
		return platform.Reading{}, false
	}
	r := unknown
	kind, _ := platform.ReadingKind(category, name)
	n, isNumber := oldNumber(v)
	s, isText := v.(string)
	b, isBool := v.(bool)
	switch {
	case v == nil:
	case kind == platform.KindNumber && isNumber:
		if from.percent != nil {
			n = from.percent(n)
		}
		if math.IsInf(n, 0) {
			return platform.Reading{}, false
		}
		r = num(n)
	case kind == platform.KindText && isText:
		r = text(s)
	case kind == platform.KindBool && isBool:
		r = flag(b)
	default:
		return platform.Reading{}, false
	}
	if category == "climate" && name != "action" {
		r.Unit = "°C"
	}
	return r, true
}

// oldCanDo tells whether the entity with attrs could carry out action in mode ("" for an
// action without modes): true when it reports nothing that says otherwise.
func oldCanDo(category, action, mode string, attrs map[string]any) bool {
	if from := oldModeLists[category]; from.action == action {
		list, known := attrs[from.attribute].([]any)
		return !known || slices.Contains(list, any(mode))
	}
	need := action
	if mode != "" {
		need += ":" + mode
	}
	bit, needs := oldFeatures[category][need]
	return !needs || oldHas(attrs, bit)
}

// takes tells whether the core takes caps for an entity that can carry out action in mode.
func takes(caps map[string]platform.ActionCap, action, mode string) bool {
	c, ok := caps[action]
	return caps == nil || ok && (c.Modes == nil || slices.Contains(c.Modes, mode))
}

// modesToTry are the modes the caps and the oracle are asked about for action: those of the
// features, and those of the entity's list that are identifiers, with some more.
func modesToTry(category, action string, attrs map[string]any) []string {
	var out []string
	for need := range oldFeatures[category] {
		if of, mode, ok := strings.Cut(need, ":"); ok && of == action {
			out = append(out, mode)
		}
	}
	if from := oldModeLists[category]; from.action == action {
		out = append(out, "color_temp", "brightness", "onoff", "heat", "auto", "heat_cool", "off")
		list, _ := attrs[from.attribute].([]any)
		for _, m := range list[:min(len(list), platform.MaxModes)] {
			if s, ok := m.(string); ok && isMode(s) {
				out = append(out, s)
			}
		}
	}
	if out == nil {
		return []string{""}
	}
	return out
}

// isMode tells whether s is an identifier, as the caps take a mode.
func isMode(s string) bool {
	return s != "" && len(s) <= platform.MaxTermLength && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e })
}

// textFits tells whether s is text the contract takes, up to limit bytes.
func textFits(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// stateDifferences lists where StateOf parts from the oracle on raw, an entity of category.
func stateDifferences(t *testing.T, raw State, category string) {
	t.Helper()
	got := StateOf(raw, category, "", "°C")
	want := map[string]platform.Reading{}
	for name := range oldReadings[category] {
		if r, ok := oldReading(category, name, raw.Attributes); ok {
			want[name] = r
		}
	}
	for name, r := range got.Readings {
		if name == "state" || name == "class" {
			continue
		}
		if w, ok := want[name]; !ok || r != w {
			t.Errorf("reading %s = %+v, want %+v (%v)", name, r, w, ok)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("no readings %v", want)
	}
	checkStateReading(t, raw, category, got)
	for _, action := range capActions[category] {
		for _, mode := range modesToTry(category, action, raw.Attributes) {
			if can, want := takes(got.Caps, action, mode), oldCanDo(category, action, mode, raw.Attributes); can != want {
				t.Errorf("%s %s with %v: can do = %v, want %v", action, mode, got.Caps, can, want)
			}
		}
	}
}

// checkStateReading compares the readings "state" and "class" and whether the entity is
// available with what the core read of raw.
func checkStateReading(t *testing.T, raw State, category string, got platform.State) {
	t.Helper()
	if got.Available != (raw.State != "unavailable") {
		t.Errorf("%q: available = %v", raw.State, got.Available)
	}
	r, ok := got.Readings["state"]
	domain, _, _ := strings.Cut(raw.EntityID, ".")
	listed := category != "other" || slices.Contains([]string{"fan", "vacuum", "valve", "humidifier", "water_heater", "siren",
		"input_boolean", "input_number", "input_select", "number", "select"}, domain)
	switch {
	case ok != listed:
		t.Errorf("a state of %s = %v, want %v", raw.EntityID, ok, listed)
	case ok && (raw.State == "unavailable" || raw.State == "unknown"):
		if r.Quality != platform.QualityUnknown {
			t.Errorf("%q: %+v, want one nobody knows", raw.State, r)
		}
	case ok && r.Value.Text != raw.State:
		t.Errorf("state %q, want %q", r.Value.Text, raw.State)
	}
	// A unit the contract refuses is dropped, and the state stays (#238 step 2b).
	unit, _ := raw.Attributes["unit_of_measurement"].(string)
	if category != "sensor" || !textFits(unit, platform.MaxUnitBytes) {
		unit = ""
	}
	if r.Unit != unit {
		t.Errorf("unit %q, want %q", r.Unit, unit)
	}
	// The class of a cover is the registry's (none here), never the attribute (#276); a value
	// that is no text is no class.
	var want platform.Reading
	class, has := raw.Attributes["device_class"]
	if name, isText := class.(string); isText {
		want = text(name)
	} else if has && class == nil {
		want = unknown
	}
	if category == "cover" || category == "gate" {
		want = platform.Reading{}
	}
	if got.Readings["class"] != want {
		t.Errorf("class %+v, want %+v", got.Readings["class"], want)
	}
}

// Every state the tests of the core start from is one the oracle reads alike.
func TestStateOfAgreesWithTheOracle(t *testing.T) {
	for _, tc := range coreStates {
		t.Run(tc.raw.EntityID, func(t *testing.T) { stateDifferences(t, tc.raw, tc.category) })
	}
}

// Every feature alone: the entity can do what it stands for and nothing else that needs one.
func TestStateOfAgreesWithTheOracleOnEveryFeature(t *testing.T) {
	for category := range capActions {
		for bit := range 32 {
			stateDifferences(t, State{EntityID: "x.y", State: "on", Attributes: map[string]any{"supported_features": float64(uint64(1) << bit)}}, category)
		}
	}
}

// oracleCategories are the categories of the fuzz target.
var oracleCategories = []string{"light", "switch", "climate", "cover", "gate", "lock", "alarm", "camera", "media", "sensor", "scene", "script", "other"}

// FuzzStateOf makes a state of the platform contract of any state of Home Assistant: the
// oracle reads both alike, and the platform's checks take it as it is, except for texts and
// modes beyond the contract's limits.
func FuzzStateOf(f *testing.F) {
	for _, tc := range coreStates {
		attrs, err := json.Marshal(tc.raw.Attributes)
		if err != nil {
			f.Fatal(err)
		}
		domain, _, _ := strings.Cut(tc.raw.EntityID, ".")
		f.Add(uint8(max(slices.Index(oracleCategories, tc.category), 0)), domain, tc.raw.State, attrs)
	}
	f.Add(uint8(9), "sensor", "12", []byte(`{"unit_of_measurement":"\u202ekW","device_class":"power"}`))
	f.Add(uint8(0), "light", "on", []byte(`{"supported_color_modes":["hs","hs","a b",3],"supported_features":"1"}`))
	f.Fuzz(func(t *testing.T, category uint8, domain, state string, attrs []byte) {
		var attributes map[string]any
		if json.Unmarshal(attrs, &attributes) != nil || strings.Contains(domain, ".") {
			return
		}
		cat := oracleCategories[int(category)%len(oracleCategories)]
		raw := State{EntityID: domain + ".fuzz", State: state, Attributes: attributes}
		stateDifferences(t, raw, cat)
		checkContract(t, raw, cat)
	})
}

// checkContract passes the state of raw through the platform's checks: they keep all of it
// but texts too long or not printable and a list of too many modes.
func checkContract(t *testing.T, raw State, category string) {
	t.Helper()
	st := StateOf(raw, category, "", "°C")
	fits := textFits(raw.State, platform.MaxTextBytes)
	for _, r := range st.Readings {
		fits = fits && textFits(r.Value.Text, platform.MaxTextBytes)
	}
	for _, c := range st.Caps {
		fits = fits && len(c.Modes) <= platform.MaxModes
	}
	out, rejected, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{st}},
		func(string) (string, bool) { return category, true }, testVocabulary{})
	if err != nil {
		t.Fatalf("CheckStates: %v", err)
	}
	if fits && (len(rejected) != 0 || !reflect.DeepEqual(out.States[0], st)) {
		t.Errorf("CheckStates left %+v of %+v: %v", out.States, st, rejected)
	}
}
