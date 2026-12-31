// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// SPEC-v0 section 4.5: the agent names the parameters as the vocabulary does, in its units,
// as whole numbers (#238 step 4, S4-F1); the evaluation gets them as they are. A value that
// is no integer in the unit makes the request invalid; it is never dropped or rounded.
func TestRequestParameters(t *testing.T) {
	const (
		volumeHint       = "invalid_params: volume is in percent: a level of 0.33 is 33"
		volumeRange      = "invalid_params: volume must be an integer between 0 and 100 (percent)"
		celsiusHint      = "invalid_params: temperature is in hundredths of a degree Celsius: 21.5 °C is 2150"
		celsiusRange     = "invalid_params: temperature must be an integer between -5000 and 10000 (hundredths of a degree Celsius)"
		fahrenheitHint   = "invalid_params: temperature_f is in hundredths of a degree Fahrenheit: 70.5 °F is 7050"
		fahrenheitRange  = "invalid_params: temperature_f must be an integer between -5800 and 21200 (hundredths of a degree Fahrenheit)"
		setpointRule     = "invalid_params: temperature, or temperature_low with temperature_high, is required"
		setpointRuleF    = "invalid_params: temperature_f, or temperature_low_f with temperature_high_f, is required"
		unexpectedUnitIn = "invalid_params: temperature cannot be checked in a household that uses K"
	)
	tests := []struct {
		name             string
		category, action string
		params           map[string]any
		unit             string
		want             map[string]evaluator.Value
		wantErr          string // the exact error text; empty: no error
		unitUnknown      bool   // the error is errTemperatureUnitUnknown
	}{
		{name: "brightness in percent", category: "light", action: "set", params: map[string]any{"brightness": json.Number("40")}, unit: "°C", want: integers(map[string]int64{"brightness": 40})},
		{name: "brightness finer than a percent", category: "light", action: "set", params: map[string]any{"brightness": 40.5}, unit: "°C",
			wantErr: "invalid_params: brightness must be an integer between 0 and 100 (percent)"},
		{name: "colour temperature is evaluated", category: "light", action: "set", params: map[string]any{"color_temp_kelvin": 3000.0}, unit: "°C",
			want: integers(map[string]int64{"color_temp_kelvin": 3000})},
		{name: "colour temperature out of range", category: "light", action: "set", params: map[string]any{"color_temp_kelvin": 999.0}, unit: "°C",
			wantErr: "invalid_params: color_temp_kelvin must be an integer between 1000 and 12000 (kelvin)"},
		{name: "hue: not taken yet", category: "light", action: "set", params: map[string]any{"hue": 120.0}, unit: "°C", wantErr: `invalid_params: unknown parameter "hue"`},
		{name: "saturation: not taken yet", category: "light", action: "set", params: map[string]any{"saturation": 50.0}, unit: "°C",
			wantErr: `invalid_params: unknown parameter "saturation"`},
		{name: "light set without a parameter", category: "light", action: "set", params: map[string]any{}, unit: "°C",
			wantErr: "invalid_params: set needs brightness or color_temp_kelvin"},
		{name: "temperature in hundredths of a degree", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 2150.0}, unit: "°C",
			want: integers(map[string]int64{"temperature": 2150})},
		{name: "whole hundredths written with zeros", category: "climate", action: "set_temperature", params: map[string]any{"temperature": json.Number("2100.00")}, unit: "°C",
			want: integers(map[string]int64{"temperature": 2100})},
		{name: "negative temperature", category: "climate", action: "set_temperature", params: map[string]any{"temperature": -525.0}, unit: "°C",
			want: integers(map[string]int64{"temperature": -525})},
		{name: "temperature in degrees: the hint", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 21.5}, unit: "°C", wantErr: celsiusHint},
		{name: "a fraction of a hundredth", category: "climate", action: "set_temperature", params: map[string]any{"temperature": json.Number("2150.5")}, unit: "°C", wantErr: celsiusHint},
		{name: "temperature out of range", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 10001.0}, unit: "°C", wantErr: celsiusRange},
		{name: "temperature at the ends", category: "climate", action: "set_temperature", params: map[string]any{"temperature": -5000.0}, unit: "°C",
			want: integers(map[string]int64{"temperature": -5000})},
		{name: "temperature as text", category: "climate", action: "set_temperature", params: map[string]any{"temperature": "2150"}, unit: "°C", wantErr: celsiusRange},
		// Spec #21 part B: a °F household gives temperature_f, never a converted temperature.
		{name: "Fahrenheit household", category: "climate", action: "set_temperature", params: map[string]any{"temperature_f": 7000.0}, unit: "°F",
			want: integers(map[string]int64{"temperature_f": 7000})},
		{name: "Fahrenheit above the Celsius range", category: "climate", action: "set_temperature", params: map[string]any{"temperature_f": 10150.0}, unit: "°F",
			want: integers(map[string]int64{"temperature_f": 10150})},
		{name: "Fahrenheit in degrees: the hint", category: "climate", action: "set_temperature", params: map[string]any{"temperature_f": 70.5}, unit: "°F", wantErr: fahrenheitHint},
		{name: "Fahrenheit out of range", category: "climate", action: "set_temperature", params: map[string]any{"temperature_f": 21201.0}, unit: "°F", wantErr: fahrenheitRange},
		{name: "Celsius in a Fahrenheit household", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 2100.0}, unit: "°F",
			wantErr: "invalid_params: temperature is in hundredths of a degree Celsius, and this household uses °F: use temperature_f"},
		{name: "Fahrenheit in a Celsius household", category: "climate", action: "set_temperature", params: map[string]any{"temperature_high_f": 7000.0, "temperature_low_f": 6000.0}, unit: "°C",
			wantErr: "invalid_params: temperature_high_f is in hundredths of a degree Fahrenheit, and this household uses °C: use temperature_high"},
		{name: "unexpected unit: refused", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 2100.0}, unit: "K", wantErr: unexpectedUnitIn},
		{name: "unknown unit: not the agent's fault", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 2100.0}, unit: "", unitUnknown: true},
		{name: "unknown unit, Fahrenheit", category: "climate", action: "set_temperature", params: map[string]any{"temperature_f": 7000.0}, unit: "", unitUnknown: true},
		{name: "unknown unit, temperature missing", category: "climate", action: "set_temperature", params: nil, unit: "", wantErr: setpointRule},
		{name: "Fahrenheit household, temperature missing", category: "climate", action: "set_temperature", params: nil, unit: "°F", wantErr: setpointRuleF},
		// Spec #84: a range setpoint is temperature_low with temperature_high, in the household's unit.
		{name: "range setpoint", category: "climate", action: "set_temperature", params: map[string]any{"temperature_low": 1800.0, "temperature_high": 2250.0}, unit: "°C",
			want: integers(map[string]int64{"temperature_low": 1800, "temperature_high": 2250})},
		{name: "range setpoint in Fahrenheit", category: "climate", action: "set_temperature", params: map[string]any{"temperature_low_f": 6500.0, "temperature_high_f": 7200.0}, unit: "°F",
			want: integers(map[string]int64{"temperature_low_f": 6500, "temperature_high_f": 7200})},
		{name: "range end in degrees", category: "climate", action: "set_temperature", params: map[string]any{"temperature_low": 18.5, "temperature_high": 2200.0}, unit: "°C",
			wantErr: "invalid_params: temperature_low is in hundredths of a degree Celsius: 21.5 °C is 2150"},
		{name: "half a range", category: "climate", action: "set_temperature", params: map[string]any{"temperature_low": 1800.0}, unit: "°C",
			wantErr: "invalid_params: temperature_low and temperature_high go together"},
		{name: "half a range in Fahrenheit", category: "climate", action: "set_temperature", params: map[string]any{"temperature_high_f": 7000.0}, unit: "°F",
			wantErr: "invalid_params: temperature_low_f and temperature_high_f go together"},
		{name: "a temperature and a range", category: "climate", action: "set_temperature", params: map[string]any{"temperature": 2100.0, "temperature_low": 1800.0, "temperature_high": 2200.0}, unit: "°C",
			wantErr: "invalid_params: temperature or temperature_low with temperature_high, not both"},
		{name: "range while the unit is unknown", category: "climate", action: "set_temperature", params: map[string]any{"temperature_low": 1800.0, "temperature_high": 2200.0}, unit: "", unitUnknown: true},
		{name: "mode", category: "climate", action: "set_mode", params: map[string]any{"mode": "auto"}, unit: "°C", want: map[string]evaluator.Value{"mode": evaluator.StringValue("auto")}},
		{name: "a mode Home Assistant has none for: valid", category: "climate", action: "set_mode", params: map[string]any{"mode": "emergency_heat"}, unit: "°C",
			want: map[string]evaluator.Value{"mode": evaluator.StringValue("emergency_heat")}},
		{name: "Home Assistant's heat_cool is no mode", category: "climate", action: "set_mode", params: map[string]any{"mode": "heat_cool"}, unit: "°C",
			wantErr: "invalid_params: mode must be one of off, auto, cool, heat, emergency_heat, precooling, fan_only, dry, sleep"},
		{name: "arm without a mode", category: "alarm", action: "arm", params: nil, unit: "°C", wantErr: "invalid_params: mode is required"},
		{name: "arm with an unknown mode", category: "alarm", action: "arm", params: map[string]any{"mode": "panic"}, unit: "°C",
			wantErr: "invalid_params: mode must be one of home, away, night, vacation, custom_bypass"},
		{name: "position", category: "cover", action: "set_position", params: map[string]any{"position": 30.0}, unit: "°C", want: integers(map[string]int64{"position": 30})},
		{name: "position as text", category: "cover", action: "set_position", params: map[string]any{"position": "30"}, unit: "°C",
			wantErr: "invalid_params: position must be an integer between 0 and 100 (percent)"},
		{name: "position with a fraction: no hint", category: "cover", action: "set_position", params: map[string]any{"position": 30.5}, unit: "°C",
			wantErr: "invalid_params: position must be an integer between 0 and 100 (percent)"},
		{name: "volume in percent", category: "media", action: "set_volume", params: map[string]any{"volume": 37.0}, unit: "°C", want: integers(map[string]int64{"volume": 37})},
		{name: "volume as a level: the hint", category: "media", action: "set_volume", params: map[string]any{"volume": 0.37}, unit: "°C", wantErr: volumeHint},
		{name: "volume above full", category: "media", action: "set_volume", params: map[string]any{"volume": 101.0}, unit: "°C", wantErr: volumeRange},
		{name: "volume as text", category: "media", action: "set_volume", params: map[string]any{"volume": "37"}, unit: "°C", wantErr: volumeRange},
		{name: "silence", category: "media", action: "set_volume", params: map[string]any{"volume": 0.0}, unit: "°C", want: integers(map[string]int64{"volume": 0})},
		{name: "volume in a Fahrenheit household", category: "media", action: "set_volume", params: map[string]any{"volume": 50.0}, unit: "°F", want: integers(map[string]int64{"volume": 50})},
		{name: "action without parameters", category: "light", action: "turn_on", unit: "°C"},
		{name: "action outside the vocabulary: left to the decision", category: "light", action: "explode", params: map[string]any{"x": 1.0}, unit: "°C"},
		{name: "unknown category: left to the decision", category: "toaster", action: "set", params: map[string]any{"brightness": 40.0}, unit: "°C"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := requestParameters(tt.category, tt.action, tt.params, tt.unit)
			switch {
			case tt.unitUnknown:
				if !errors.Is(err, errTemperatureUnitUnknown) || errors.Is(err, errInvalidParams) {
					t.Fatalf("error = %v, want only errTemperatureUnitUnknown", err)
				}
			case tt.wantErr != "":
				if err == nil || err.Error() != tt.wantErr || !errors.Is(err, errInvalidParams) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
			case err != nil:
				t.Fatalf("error = %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("parameters = %v, want %v", got, tt.want)
			}
		})
	}
}

// The names of Home Assistant that agents gave until #238 step 4 are refused, with what to
// use instead; there is no transition (S4-F1). Each is refused only where it was a
// parameter; elsewhere it is unknown, as any other name.
func TestOldNamesAreRefusedWithTheNewOnes(t *testing.T) {
	tests := []struct {
		category, action, name, unit string
		want                         string
	}{
		{"light", "set", "brightness_pct", "°C", "invalid_params: brightness_pct is no parameter of light.set; use brightness (percent, 0 to 100)"},
		{"media", "set_volume", "volume_level", "°C", "invalid_params: volume_level is no parameter of media.set_volume; use volume (percent, 0 to 100)"},
		{"climate", "set_mode", "hvac_mode", "°C", "invalid_params: hvac_mode is no parameter of climate.set_mode; use mode (heat_cool is auto)"},
		{"climate", "set_temperature", "target_temp_low", "°C",
			"invalid_params: target_temp_low is no parameter of climate.set_temperature; use temperature_low with temperature_high (hundredths of a degree Celsius)"},
		{"climate", "set_temperature", "target_temp_high", "°C",
			"invalid_params: target_temp_high is no parameter of climate.set_temperature; use temperature_high with temperature_low (hundredths of a degree Celsius)"},
		{"climate", "set_temperature", "target_temp_low", "°F",
			"invalid_params: target_temp_low is no parameter of climate.set_temperature; use temperature_low_f with temperature_high_f (hundredths of a degree Fahrenheit)"},
		{"climate", "set_temperature", "target_temp_high", "°F",
			"invalid_params: target_temp_high is no parameter of climate.set_temperature; use temperature_high_f with temperature_low_f (hundredths of a degree Fahrenheit)"},
		{"climate", "set_temperature", "target_temp_low", "",
			"invalid_params: target_temp_low is no parameter of climate.set_temperature; use temperature_low with temperature_high (hundredths of a degree Celsius)"},
		{"light", "turn_on", "brightness_pct", "°C", `invalid_params: unknown parameter "brightness_pct"`},
		{"cover", "set_position", "volume_level", "°C", `invalid_params: unknown parameter "volume_level"`},
	}
	for _, tc := range tests {
		params := map[string]any{tc.name: json.Number("40")}
		if _, err := requestParameters(tc.category, tc.action, params, tc.unit); err == nil || err.Error() != tc.want || !errors.Is(err, errInvalidParams) {
			t.Errorf("%s %s %s in %q: %v, want %q", tc.category, tc.action, tc.name, tc.unit, err, tc.want)
		}
		if _, err := buildCall(tc.category+".x", "", tc.category, tc.action, params, tc.unit); err == nil || err.Error() != tc.want {
			t.Errorf("buildCall %s %s %s: %v, want %q", tc.category, tc.action, tc.name, err, tc.want)
		}
	}
}

// Every parameter the core takes is one the vocabulary file declares, of the type the core
// expects; the ranges, permitted values, required parameters and alternatives are the
// file's. A table that drifted from the file would panic at start (withParameters).
func TestTheParametersAreTheVocabularys(t *testing.T) {
	light := vocabulary["light"]["set"].params
	if b := light["brightness"]; b.kind != kindInt || b.min != 0 || b.max != 100 || b.required {
		t.Errorf("brightness = %+v", b)
	}
	if c := light["color_temp_kelvin"]; c.kind != kindInt || c.min != 1000 || c.max != 12000 {
		t.Errorf("color_temp_kelvin = %+v", c)
	}
	if _, ok := light["hue"]; ok {
		t.Error("hue is taken")
	}
	if m := vocabulary["climate"]["set_mode"].params["mode"]; m.kind != kindEnum || !m.required ||
		!slices.Equal(m.values, []string{"off", "auto", "cool", "heat", "emergency_heat", "precooling", "fan_only", "dry", "sleep"}) {
		t.Errorf("climate mode = %+v", m)
	}
	if m := vocabulary["alarm"]["arm"].params["mode"]; !m.required || !slices.Equal(m.values, []string{"home", "away", "night", "vacation", "custom_bypass"}) {
		t.Errorf("arm mode = %+v", m)
	}
	if v := vocabulary["media"]["set_volume"].params["volume"]; !v.required || v.min != 0 || v.max != 100 {
		t.Errorf("volume = %+v", v)
	}
	if p := vocabulary["cover"]["set_position"].params["position"]; !p.required || p.min != 0 || p.max != 100 {
		t.Errorf("position = %+v", p)
	}
	temperature := vocabulary["climate"]["set_temperature"]
	want := [][]string{{"temperature"}, {"temperature_f"}, {"temperature_low", "temperature_high"}, {"temperature_low_f", "temperature_high_f"}}
	if !slices.EqualFunc(temperature.oneOf, want, slices.Equal) {
		t.Errorf("alternatives = %v", temperature.oneOf)
	}
	for name, p := range temperature.params {
		if p.kind != kindInt || p.required || p.unit == "" || p.scale != 100 {
			t.Errorf("%s = %+v", name, p)
		}
	}
	celsiusSpec, _ := specFor("climate", "set_temperature", celsius)
	fahrenheitSpec, _ := specFor("climate", "set_temperature", fahrenheit)
	if len(celsiusSpec.params) != 3 || len(fahrenheitSpec.params) != 3 || celsiusSpec.params["temperature"].unit != celsius ||
		fahrenheitSpec.params["temperature_f"].unit != fahrenheit {
		t.Errorf("°C %v, °F %v", celsiusSpec.params, fahrenheitSpec.params)
	}
	if !slices.EqualFunc(fahrenheitSpec.oneOf, [][]string{{"temperature_f"}, {"temperature_low_f", "temperature_high_f"}}, slices.Equal) {
		t.Errorf("°F alternatives = %v", fahrenheitSpec.oneOf)
	}
	if !slices.EqualFunc(celsiusSpec.oneOf, [][]string{{"temperature"}, {"temperature_low", "temperature_high"}}, slices.Equal) {
		t.Errorf("°C alternatives = %v", celsiusSpec.oneOf)
	}
	if v, _ := specFor("media", "set_volume", fahrenheit); !maps.EqualFunc(v.params, vocabulary["media"]["set_volume"].params, func(a, b param) bool { return a.min == b.min && a.max == b.max }) {
		t.Errorf("volume in °F = %v", v.params)
	}
}

// A vocabulary entry the core cannot take is a bug: paramOf refuses it, withParameters
// panics with its name.
func TestParamOfRefusesWhatTheCoreCannotTake(t *testing.T) {
	low, high := int64(0), int64(100)
	for name, tc := range map[string]struct {
		v    vocabularyParameter
		rule paramRule
		want string // the error names what is missing
	}{
		"a text without values": {vocabularyParameter{Type: "string"}, paramRule{scale: 1}, `type "string" without permitted values is not taken`},
		"another type":          {vocabularyParameter{Type: "boolean"}, paramRule{scale: 1}, `type "boolean" without permitted values is not taken`},
		"no range":              {vocabularyParameter{Type: "integer"}, paramRule{scale: 1}, "no range"},
		"a range of one value":  {vocabularyParameter{Type: "integer", Minimum: &low, Maximum: &low}, paramRule{scale: 1}, "no range"},
		"only a minimum":        {vocabularyParameter{Type: "integer", Minimum: &low}, paramRule{scale: 1}, "no range"},
		"a range the wrong way": {vocabularyParameter{Type: "integer", Minimum: &high, Maximum: &low}, paramRule{scale: 1}, "no range"},
		"no scale":              {vocabularyParameter{Type: "integer", Minimum: &low, Maximum: &high}, paramRule{}, "no scale"},
		"a negative scale":      {vocabularyParameter{Type: "integer", Minimum: &low, Maximum: &high}, paramRule{scale: -1}, "no scale"},
		"neither":               {vocabularyParameter{Type: "integer"}, paramRule{}, "no range and no scale"},
	} {
		if p, err := paramOf(tc.v, tc.rule); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %+v, %v, want the error %q", name, p, err, tc.want)
		}
	}
	if p, err := paramOf(vocabularyParameter{Type: "integer"}, paramRule{scale: 100, min: -5, max: 5}); err != nil || p.min != -5 || p.max != 5 {
		t.Errorf("the core's range: %+v, %v", p, err)
	}
	if p, err := paramOf(vocabularyParameter{Type: "integer", Minimum: &low, Maximum: &high}, paramRule{scale: 1, min: -5, max: 5}); err != nil || p.min != 0 || p.max != 100 {
		t.Errorf("the vocabulary's range first: %+v, %v", p, err)
	}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "set_position") {
			t.Errorf("recovered %v", r)
		}
	}()
	withParameters(map[string]map[string]actionSpec{"light": {"set": {}}, "climate": {"set_temperature": {}, "set_mode": {}},
		"alarm": {"arm": {}}, "media": {"set_volume": {}}})
}

// What is executed is exactly what was evaluated: the value the agent gave, by its exact
// decimal value. A number that is no whole step of the unit is refused, also where binary
// floating point would round it to one (SPEC-v0 section 4.5).
func TestNumbersAreReadExactly(t *testing.T) {
	tests := []struct {
		name     string
		category string
		action   string
		param    string
		sent     any
		want     any // nil: refused
		evaluate int64
	}{
		{"volume", "media", "set_volume", "volume", json.Number("29"), int64(29), 29},
		{"volume as float", "media", "set_volume", "volume", 29.0, int64(29), 29},
		{"volume a little off", "media", "set_volume", "volume", json.Number("33.000000099"), nil, 0},
		{"temperature", "climate", "set_temperature", "temperature", json.Number("1999"), int64(1999), 1999},
		{"temperature a little off", "climate", "set_temperature", "temperature", json.Number("1999.0000001"), nil, 0},
		{"exponent", "light", "set", "brightness", json.Number("2e1"), int64(20), 20},
		{"a fraction with an exponent", "climate", "set_temperature", "temperature", json.Number("2.15e3"), int64(2150), 2150},
		{"trailing zeros", "light", "set", "brightness", json.Number("20.000"), int64(20), 20},
		{"a fraction floating point rounds away", "light", "set", "brightness", json.Number("50.00000000000000000001"), nil, 0},
		{"a huge exponent", "light", "set", "brightness", json.Number("1e400"), nil, 0},
		{"a tiny exponent", "light", "set", "brightness", json.Number("1e-400"), nil, 0},
		{"no JSON number", "light", "set", "brightness", json.Number("0x10"), nil, 0},
		{"out of range", "cover", "set_position", "position", json.Number("101"), nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entity := tt.category + ".x"
			call, err := buildCall(entity, "", tt.category, tt.action, map[string]any{tt.param: tt.sent}, "°C")
			if tt.want == nil {
				if err == nil {
					t.Fatalf("sent %v: %v, want refused", tt.sent, call.Params)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if call.Params[tt.param] != tt.want {
				t.Errorf("sent %v, want %v", call.Params[tt.param], tt.want)
			}
			got, err := requestParameters(tt.category, tt.action, map[string]any{tt.param: tt.sent}, "°C")
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range got {
				if n, _ := v.AsInteger(); n != tt.evaluate {
					t.Errorf("evaluated %v, want %d", v, tt.evaluate)
				}
			}
		})
	}
}

// The modes of the vocabulary are evaluated and executed as the agent gives them (S4-F2:
// the adapter maps auto); Home Assistant's names and any other value are refused.
func TestClimateModes(t *testing.T) {
	for _, mode := range []string{"off", "auto", "cool", "heat", "emergency_heat", "precooling", "fan_only", "dry", "sleep"} {
		got, err := requestParameters("climate", "set_mode", map[string]any{"mode": mode}, "°C")
		if s, _ := got["mode"].AsString(); err != nil || s != mode || len(got) != 1 {
			t.Errorf("%s: %v, %v", mode, got, err)
		}
		call, err := buildCall("climate.x", "", "climate", "set_mode", map[string]any{"mode": mode}, "°C")
		if err != nil || call.Params["mode"] != mode || call.Action != "set_mode" {
			t.Errorf("%s: call %+v, %v", mode, call, err)
		}
		params, err := commandParams(call)
		if want := (map[string]platform.Value{"mode": {Kind: platform.KindText, Text: mode}}); err != nil || !maps.Equal(params, want) {
			t.Errorf("%s: command params %v, %v", mode, params, err)
		}
	}
	for _, mode := range []any{"heat_cool", "eco", "Heat", 4, nil} {
		if got, err := requestParameters("climate", "set_mode", map[string]any{"mode": mode}, "°C"); err == nil {
			t.Errorf("%v: %v, want refused", mode, got)
		}
	}
	if _, err := requestParameters("climate", "set_mode", nil, "°C"); err == nil {
		t.Error("set_mode without a mode was accepted")
	}
}

// Values reaching the evaluation have been checked; one of another type fails closed
// instead of being dropped.
func TestEvaluationParametersFailClosed(t *testing.T) {
	for name, data := range map[string]map[string]any{
		"a float":       {"volume": 33.0},
		"a JSON number": {"position": json.Number("30")},
		"an int":        {"position": 30},
		"not finite":    {"temperature": math.Inf(1)},
		"a list":        {"mode": []any{"heat"}},
	} {
		if got, err := evaluationParameters(data); err == nil {
			t.Errorf("%s: evaluationParameters = %v, want an error", name, got)
		}
	}
	got, err := evaluationParameters(map[string]any{"position": int64(30), "mode": "night"})
	if err != nil || len(got) != 2 || got["position"] != evaluator.IntegerValue(30) || got["mode"] != evaluator.StringValue("night") {
		t.Errorf("checked values: %v, %v", got, err)
	}
	if got, err := evaluationParameters(map[string]any{}); got != nil || err != nil {
		t.Errorf("none: %v, %v", got, err)
	}
}

// A temperature is executed in the household's unit, within that unit's range: 101 °F is
// a valid setting, 101 °C is not (spec #21 part B).
// A household's spec has the temperatures of its unit only: those in degrees Fahrenheit
// where it uses them, those in degrees Celsius in any other; an action without
// temperatures stays as it is.
func TestInUnitKeepsTheHouseholdsTemperatures(t *testing.T) {
	for unit, want := range map[string][]string{
		celsius:    {"temperature", "temperature_high", "temperature_low"},
		fahrenheit: {"temperature_f", "temperature_high_f", "temperature_low_f"},
		"":         {"temperature", "temperature_high", "temperature_low"},
		"K":        {"temperature", "temperature_high", "temperature_low"},
	} {
		spec := vocabulary["climate"]["set_temperature"].inUnit(unit)
		if got := slices.Sorted(maps.Keys(spec.params)); !slices.Equal(got, want) {
			t.Errorf("in %q: %v, want %v", unit, got, want)
		}
		if len(spec.oneOf) != 2 {
			t.Errorf("in %q: alternatives %v", unit, spec.oneOf)
		}
	}
	light := vocabulary["light"]["set"]
	if got := light.inUnit(fahrenheit); !maps.EqualFunc(got.params, light.params, func(a, b param) bool { return a.unit == b.unit && a.min == b.min }) {
		t.Errorf("light set in °F: %v", got.params)
	}
}

func TestTemperatureRangePerUnit(t *testing.T) {
	if _, err := buildCall("climate.living_room", "", "climate", "set_temperature", map[string]any{"temperature_f": 10100.0}, "°F"); err != nil {
		t.Errorf("101 °F: %v", err)
	}
	if _, err := buildCall("climate.living_room", "", "climate", "set_temperature", map[string]any{"temperature": 10100.0}, "°C"); !errors.Is(err, errInvalidParams) {
		t.Errorf("101 °C: %v", err)
	}
}

// Spec #21 part B end to end: a limit in degrees Fahrenheit applies in a °F household and
// never in a °C one, where the request carries temperature instead; the agent learns the
// limit as it sends the value, in hundredths.
func TestFahrenheitLimit(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating-f", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "allow",
				"constraints": map[string]any{"temperature_f": map[string]any{"min": 6000, "max": 7500}}},
		}
	})
	s := h.session()
	for _, tc := range []struct {
		unit    string
		name    string
		value   float64
		wantErr string
	}{
		{"°F", "temperature_f", 7000, ""},
		{"°F", "temperature_f", 7501, "denied: no_match: allowed only with temperature_f 6000 to 7500 (0.01 °F)"},
		{"°C", "temperature", 2100, "denied: no_match"},
	} {
		h.setUnit(tc.unit)
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
			"params": map[string]any{tc.name: tc.value}})
		if errText != tc.wantErr {
			t.Errorf("%v %s: %q, want %q", tc.value, tc.unit, errText, tc.wantErr)
		}
	}
}

// A temperature confirmed in °C is not executed once the household uses °F (and the other
// way round); the human sees the unit with the value.
func TestTemperatureUnitChangedWhileTheHumanDecides(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "ask"},
		}
	})
	f.journal, h.approver = h.journal, f
	h.url = h.serve(h.log)
	f.during = func() { h.setUnit("°F") }
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature": 2100}})
	if errText != "unavailable" || len(h.ha.recorded()) != 0 {
		t.Errorf("perform_action = %q, %d calls", errText, len(h.ha.recorded()))
	}
	if e := h.lastEntry(); path(e, "result", "error") != errTemperatureUnitChanged {
		t.Errorf("audit entry = %v", e)
	}
	if reqs := f.requests(); len(reqs) != 1 || reqs[0].Params["temperature"] != "21 °C" {
		t.Errorf("shown = %v", reqs[0].Params)
	}
}

// integers are the parameters of an evaluation that are all integers; nil for none.
func integers(in map[string]int64) map[string]evaluator.Value {
	if in == nil {
		return nil
	}
	out := make(map[string]evaluator.Value, len(in))
	for name, n := range in {
		out[name] = evaluator.IntegerValue(n)
	}
	return out
}

// params is read from the arguments as sent: exactly the key "params", the last of
// duplicates as the SDK validated it, numbers as json.Number.
func TestExactParams(t *testing.T) {
	read := func(args string) (map[string]any, error) {
		return exactParams(&sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(args)}})
	}
	for args, want := range map[string]map[string]any{
		`{"params":{"brightness":50.00000000000000000001}}`: {"brightness": json.Number("50.00000000000000000001")},
		`{"params":{"a":1},"params":{"b":2}}`:               {"b": json.Number("2")},
		`{"Params":{"a":1}}`:                                nil,
		`{"entity_id":"light.x"}`:                           nil,
		`{"params":null}`:                                   nil,
		`{}`:                                                nil,
	} {
		got, err := read(args)
		if err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: %v, %v; want %v", args, got, err, want)
		}
	}
	for _, args := range []string{`[]`, `{"params":[1]}`, `{"params":"x"}`} {
		if got, err := read(args); err == nil {
			t.Errorf("%s: %v, want an error", args, got)
		}
	}
	if got, err := exactParams(nil); got != nil || err != nil {
		t.Errorf("without a request: %v, %v", got, err)
	}
}

func TestExactStepsEdges(t *testing.T) {
	for value, want := range map[any]bool{
		json.Number("1234567890123456789012345678901"):  false, // 31 digits: a number, out of range
		json.Number("12345678901234567890123456789012"): false, // 32 digits: no number here
		json.Number("-0"):   true,
		json.Number("2E1"):  true,
		json.Number("2e+1"): true,
		true:                false,
		"20":                false,
		math.NaN():          false,
	} {
		if _, ok := exactSteps(value, 1); ok != want {
			t.Errorf("exactSteps(%v) = %t, want %t", value, ok, want)
		}
	}
}

// Spec #84: the arming mode is a parameter of the evaluation, as the agent names it; the
// vocabulary's five modes are Home Assistant's five arming services.
func TestArmModeIsEvaluated(t *testing.T) {
	for _, mode := range []string{"home", "away", "night", "vacation", "custom_bypass"} {
		got, err := requestParameters("alarm", "arm", map[string]any{"mode": mode}, "°C")
		if err != nil || len(got) != 1 || got["mode"] != evaluator.StringValue(mode) {
			t.Errorf("%s: parameters = %v, %v", mode, got, err)
		}
		call, err := buildCall("alarm_control_panel.home", "", "alarm", "arm", map[string]any{"mode": mode}, "°C")
		if err != nil || call.Params["mode"] != mode || len(call.Params) != 1 {
			t.Errorf("%s: call = %+v, %v", mode, call, err)
		}
		params, err := commandParams(call)
		if want := (map[string]platform.Value{"mode": {Kind: platform.KindText, Text: mode}}); err != nil || !maps.Equal(params, want) {
			t.Errorf("%s: command params %v, %v", mode, params, err)
		}
	}
}

// A range setpoint goes in the household's unit and its range: 101 °F is a valid upper end.
func TestRangeSetpointIsExecutedInTheHouseholdsUnit(t *testing.T) {
	params := map[string]any{"temperature_low_f": 6000.0, "temperature_high_f": 10100.0}
	call, err := buildCall("climate.living_room", "", "climate", "set_temperature", params, "°F")
	if err != nil || call.Params["temperature_low_f"] != int64(6000) || call.Params["temperature_high_f"] != int64(10100) {
		t.Fatalf("°F: call = %+v, %v", call, err)
	}
	got, err := commandParams(call)
	want := map[string]platform.Value{"temperature_low_f": {Kind: platform.KindNumber, Number: 6000},
		"temperature_high_f": {Kind: platform.KindNumber, Number: 10100}}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("°F: command params %v, %v", got, err)
	}
	if _, err := buildCall("climate.living_room", "", "climate", "set_temperature", params, "°C"); !errors.Is(err, errInvalidParams) {
		t.Fatalf("°C: error = %v, want invalid_params", err)
	}
	celsiusParams := map[string]any{"temperature_low": 1600.0, "temperature_high": 10100.0}
	if _, err := buildCall("climate.living_room", "", "climate", "set_temperature", celsiusParams, "°C"); !errors.Is(err, errInvalidParams) {
		t.Fatalf("101 °C: error = %v, want invalid_params", err)
	}
}

// Spec #84: a range setpoint goes through like a single one: the human sees both ends with
// their unit, Home Assistant gets target_temp_low and target_temp_high, the audit entry
// has temperature_low and temperature_high.
func TestRangeSetpointEndToEnd(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "ask"},
		}
	})
	f.journal, h.approver = h.journal, f
	h.url = h.serve(h.log)
	s := h.session()
	_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature_low": 1800, "temperature_high": 2250}})
	if errText != "" {
		t.Fatalf("perform_action = %q", errText)
	}
	if reqs := f.requests(); len(reqs) != 1 || reqs[0].Params["temperature_low"] != "18 °C" || reqs[0].Params["temperature_high"] != "22.5 °C" {
		t.Errorf("shown = %v", reqs)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Action != "set_temperature" || sentParam(calls[0], "temperature_low") != 1800.0 || sentParam(calls[0], "temperature_high") != 2250.0 {
		t.Errorf("calls = %+v", calls)
	}
	if e := h.lastEntry(); path(e, "request", "parameters", "temperature_low") != float64(1800) || path(e, "request", "parameters", "temperature_high") != float64(2250) {
		t.Errorf("audit entry = %v", e)
	}
}

// A limit on one end of a range setpoint is named as the agent sends it.
func TestRangeSetpointLimitIsNamed(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "allow",
				"constraints": map[string]any{"temperature_high": map[string]any{"max": 2400}}},
		}
	})
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature_low": 1800, "temperature_high": 2500}})
	if errText != "denied: no_match: allowed only with temperature_high up to 2400 (0.01 °C)" {
		t.Errorf("above the limit: %q", errText)
	}
}
