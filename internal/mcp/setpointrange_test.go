// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"errors"
	"math"
	"testing"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// setpointReadings are the readings of a thermostat that takes setpoints from min to max,
// both reported in unit.
func setpointReadings(min, max float64, unit string) map[string]platform.Reading {
	return map[string]platform.Reading{
		"min_setpoint": {Value: platform.Value{Kind: platform.KindNumber, Number: min}, Quality: platform.QualityReported, Unit: unit},
		"max_setpoint": {Value: platform.Value{Kind: platform.KindNumber, Number: max}, Quality: platform.QualityReported, Unit: unit},
	}
}

// A temperature outside the thermostat's own setpoint range is refused before the
// decision: an agent that sends 21 for 21 °C learns that the unit is hundredths of a
// degree, instead of setting 0.21 °C. Without a known range nothing more is checked.
func TestCheckSetpointRange(t *testing.T) {
	const (
		whole21  = "invalid_params: temperature 21 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 21 °C is 2100"
		whole70F = "invalid_params: temperature_f 70 is outside this thermostat's range 4500 to 9500 (0.01 °F); the unit is hundredths of a degree: 70 °F is 7000"
		above    = "invalid_params: temperature 3501 is outside this thermostat's range 700 to 3500 (0.01 °C)"
		lowWhole = "invalid_params: temperature_low 19 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 19 °C is 1900"
		highOut  = "invalid_params: temperature_high 9000 is outside this thermostat's range 700 to 3500 (0.01 °C)"
		rounded  = "invalid_params: temperature 700 is outside this thermostat's range 701 to 3500 (0.01 °C)"
		roundedH = "invalid_params: temperature 3501 is outside this thermostat's range 700 to 3500 (0.01 °C)"
	)
	celsiusRange := setpointReadings(7, 35, celsius)
	tests := []struct {
		name             string
		category, action string
		parameters       map[string]int64
		readings         map[string]platform.Reading
		unit             string
		wantErr          string // empty: accepted
	}{
		{name: "whole degrees", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: celsiusRange, unit: celsius, wantErr: whole21},
		{name: "hundredths inside", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 2100},
			readings: celsiusRange, unit: celsius},
		{name: "on the lower bound", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 700},
			readings: celsiusRange, unit: celsius},
		{name: "on the upper bound", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 3500},
			readings: celsiusRange, unit: celsius},
		{name: "just below", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 699},
			readings: celsiusRange, unit: celsius, wantErr: "invalid_params: temperature 699 is outside this thermostat's range 700 to 3500 (0.01 °C)"},
		{name: "just above, no hint", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 3501},
			readings: celsiusRange, unit: celsius, wantErr: above},
		{name: "whole degrees on the lower bound get the hint", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 7},
			readings: celsiusRange, unit: celsius,
			wantErr: "invalid_params: temperature 7 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 7 °C is 700"},
		{name: "whole degrees on the upper bound get the hint", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 35},
			readings: celsiusRange, unit: celsius,
			wantErr: "invalid_params: temperature 35 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 35 °C is 3500"},
		{name: "a range of one setpoint is known", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 2221},
			readings: setpointReadings(22.2, 22.2, celsius), unit: celsius,
			wantErr: "invalid_params: temperature 2221 is outside this thermostat's range 2220 to 2220 (0.01 °C)"},
		{name: "range unknown", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			unit: celsius},
		{name: "only the minimum known", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: map[string]platform.Reading{"min_setpoint": celsiusRange["min_setpoint"]}, unit: celsius},
		{name: "a bound nobody knows", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: map[string]platform.Reading{"min_setpoint": {Quality: platform.QualityUnknown}, "max_setpoint": celsiusRange["max_setpoint"]}, unit: celsius},
		{name: "a bound of another kind", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: map[string]platform.Reading{"min_setpoint": {Value: platform.Value{Kind: platform.KindText, Text: "7"}, Unit: celsius},
				"max_setpoint": celsiusRange["max_setpoint"]}, unit: celsius},
		{name: "range in another unit", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(45, 95, fahrenheit), unit: celsius},
		{name: "range without a unit", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(7, 35, ""), unit: celsius},
		{name: "minimum above maximum", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(35, 7, celsius), unit: celsius},
		{name: "a bound not finite", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(math.Inf(-1), 35, celsius), unit: celsius},
		{name: "a bound not a number", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(7, math.NaN(), celsius), unit: celsius},
		{name: "a bound beyond any integer", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(7, 1e300, celsius), unit: celsius},
		{name: "a bound beyond int64", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(7, 1e99, celsius), unit: celsius},
		{name: "a maximum beyond 2^53 - 1 hundredths", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(7, 9.007199254740992e13, celsius), unit: celsius},
		{name: "a minimum beyond -(2^53 - 1) hundredths", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(-9.007199254740992e13, 0.2, celsius), unit: celsius},
		{name: "a maximum just within 2^53 - 1 hundredths", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 6},
			readings: setpointReadings(7, 9.00719925474099e13, celsius), unit: celsius,
			wantErr: "invalid_params: temperature 6 is outside this thermostat's range 700 to 9007199254740990 (0.01 °C)"},
		{name: "a minimum just within -(2^53 - 1) hundredths", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 21},
			readings: setpointReadings(-9.00719925474099e13, 0.2, celsius), unit: celsius,
			wantErr: "invalid_params: temperature 21 is outside this thermostat's range -9007199254740990 to 20 (0.01 °C)"},
		{name: "fahrenheit household", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_f": 70},
			readings: setpointReadings(45, 95, fahrenheit), unit: fahrenheit, wantErr: whole70F},
		{name: "fahrenheit inside", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_f": 7000},
			readings: setpointReadings(45, 95, fahrenheit), unit: fahrenheit},
		{name: "range low in whole degrees", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_low": 19, "temperature_high": 2300},
			readings: celsiusRange, unit: celsius, wantErr: lowWhole},
		{name: "range high outside", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_low": 1900, "temperature_high": 9000},
			readings: celsiusRange, unit: celsius, wantErr: highOut},
		{name: "range both outside: the first by name", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_low": 19, "temperature_high": 9000},
			readings: celsiusRange, unit: celsius, wantErr: "invalid_params: temperature_high 9000 is outside this thermostat's range 700 to 3500 (0.01 °C)"},
		{name: "range inside", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_low": 1900, "temperature_high": 2300},
			readings: celsiusRange, unit: celsius},
		{name: "fahrenheit range", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature_low_f": 64, "temperature_high_f": 7200},
			readings: setpointReadings(45, 95, fahrenheit), unit: fahrenheit,
			wantErr: "invalid_params: temperature_low_f 64 is outside this thermostat's range 4500 to 9500 (0.01 °F); the unit is hundredths of a degree: 64 °F is 6400"},
		{name: "minimum rounded up", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 700},
			readings: setpointReadings(7.001, 35, celsius), unit: celsius, wantErr: rounded},
		{name: "maximum rounded down", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 3501},
			readings: setpointReadings(7, 35.009, celsius), unit: celsius, wantErr: roundedH},
		{name: "decimal bounds are exact", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": 2220},
			readings: setpointReadings(22.2, 22.2, celsius), unit: celsius},
		{name: "negative bounds", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": -1050},
			readings: setpointReadings(-10.5, 5, celsius), unit: celsius},
		{name: "negative minimum rounded up", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": -1051},
			readings: setpointReadings(-10.505, 5, celsius), unit: celsius,
			wantErr: "invalid_params: temperature -1051 is outside this thermostat's range -1050 to 500 (0.01 °C)"},
		{name: "negative maximum rounded down", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": -99},
			readings: setpointReadings(-20, -0.995, celsius), unit: celsius,
			wantErr: "invalid_params: temperature -99 is outside this thermostat's range -2000 to -100 (0.01 °C)"},
		{name: "negative maximum on its bound", category: "climate", action: "set_temperature", parameters: map[string]int64{"temperature": -100},
			readings: setpointReadings(-20, -0.995, celsius), unit: celsius},
		{name: "another action", category: "climate", action: "set_mode", readings: celsiusRange, unit: celsius},
		{name: "another category", category: "light", action: "set", parameters: map[string]int64{"brightness": 21}, readings: celsiusRange, unit: celsius},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSetpointRange(tt.category, tt.action, integers(tt.parameters), tt.readings, tt.unit)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSetpointRange = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tt.wantErr || !errors.Is(err, errInvalidParams) {
				t.Fatalf("checkSetpointRange = %v, want %q wrapping invalid_params", err, tt.wantErr)
			}
		})
	}
}

// A mode is no temperature: a text among the parameters is not checked against the range.
func TestCheckSetpointRangeTextsPass(t *testing.T) {
	parameters := map[string]evaluator.Value{"temperature": evaluator.StringValue("x")}
	if err := checkSetpointRange("climate", "set_temperature", parameters, setpointReadings(7, 35, celsius), celsius); err != nil {
		t.Fatalf("checkSetpointRange = %v, want nil", err)
	}
}

// perform_action refuses whole degrees on a thermostat whose range is known before the
// decision, as any other invalid parameter: failed/invalid_params without an evaluation or
// parameters, nothing sent, nobody asked. Hundredths inside the range are executed; a
// thermostat without a known range takes the vocabulary's range as before.
func TestWholeDegreesAreRefusedOnTheThermostat(t *testing.T) {
	for _, decision := range []string{"allow", "ask"} {
		t.Run(decision, func(t *testing.T) {
			h := newHarness(t, func(d map[string]any) {
				d["rules"] = []any{
					map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": decision},
					map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
				}
			})
			h.addDevice(haDevice{EntityID: "climate.hall", Category: "climate", State: "heat", Attributes: map[string]any{"min_temp": 7.0, "max_temp": 35.0}})
			s := h.session()
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.hall", "action": "set_temperature",
				"params": map[string]any{"temperature": 21}})
			const want = "invalid_params: temperature 21 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 21 °C is 2100"
			if errText != want {
				t.Fatalf("perform_action = %q, want %q", errText, want)
			}
			if calls := h.ha.recorded(); len(calls) != 0 {
				t.Errorf("HA calls = %+v, want none", calls)
			}
			e := h.lastEntry()
			if path(e, "result", "status") != "failed" || path(e, "result", "error") != "invalid_params" || e["evaluation"] != nil ||
				path(e, "request", "parameters") != nil {
				t.Errorf("audit entry = %v", e)
			}
			// Without a known range the vocabulary's range applies, as before.
			if decision == "allow" {
				if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
					"params": map[string]any{"temperature": 21}}); errText != "" {
					t.Errorf("21 without a known range: %q, want executed", errText)
				}
				if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.hall", "action": "set_temperature",
					"params": map[string]any{"temperature": 2100}}); errText != "" {
					t.Errorf("2100 inside the range: %q, want executed", errText)
				}
			}
		})
	}
}
