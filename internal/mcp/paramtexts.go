// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

// The texts that tell an agent what is wrong with the parameters of perform_action, in one
// place (#238 step 4). Each follows "invalid_params: " and the parameter's name.

// The units of the parameters as messages name them.
const (
	textHundredthsCelsius    = "hundredths of a degree Celsius"
	textHundredthsFahrenheit = "hundredths of a degree Fahrenheit"
	textPercent              = "percent"
	textKelvin               = "kelvin"
)

// Examples for an agent that sent a fraction where the vocabulary counts whole steps.
const (
	exampleCelsius    = "21.5 °C is 2150"
	exampleFahrenheit = "70.5 °F is 7050"
	exampleVolume     = "a level of 0.33 is 33"
)

// The messages, as format strings: msgFraction with the unit and the example,
// msgRange with the range and the unit, msgOtherUnit with the parameter's unit, the
// household's and the parameter to use, msgRenamed with the action and what to use.
const (
	msgFraction    = "is in %s: %s"
	msgRange       = "must be an integer between %d and %d (%s)"
	msgOneOf       = "must be one of %s"
	msgUnknown     = "unknown parameter %q"
	msgRenamed     = "%s is no parameter of %s.%s; use %s"
	msgOtherUnit   = "%s is in %s, and this household uses %s: use %s"
	msgUnitUnknown = "%s cannot be checked in a household that uses %s"
	msgLightSet    = "set needs brightness or color_temp_kelvin"
)

// msgDeviceRange refuses a temperature outside the thermostat's own setpoint range, with
// the parameter, its value, the range and the unit; msgDeviceRangeWhole follows it when the
// value as whole degrees would be inside, with the value, the unit and its hundredths.
const (
	msgDeviceRange      = "%s %d is outside this thermostat's range %d to %d (0.01 %s)"
	msgDeviceRangeWhole = "; the unit is hundredths of a degree: %d %s is %d"
)

// renamed are the names agents gave until #238 step 4, the names of Home Assistant, per
// category and action, with what to use instead; a temperature in the household's unit.
// There is no transition: an old name is refused with this hint.
var renamed = map[string]map[string]map[string]renamedParam{
	"light": {"set": {"brightness_pct": {use: "brightness (percent, 0 to 100)"}}},
	"climate": {
		"set_temperature": {
			"target_temp_low": {use: "temperature_low with temperature_high (" + textHundredthsCelsius + ")",
				fahrenheit: "temperature_low_f with temperature_high_f (" + textHundredthsFahrenheit + ")"},
			"target_temp_high": {use: "temperature_high with temperature_low (" + textHundredthsCelsius + ")",
				fahrenheit: "temperature_high_f with temperature_low_f (" + textHundredthsFahrenheit + ")"},
		},
		"set_mode": {"hvac_mode": {use: "mode (heat_cool is auto)"}},
	},
	"media": {"set_volume": {"volume_level": {use: "volume (percent, 0 to 100)"}}},
}

// renamedParam is what an agent uses instead of an old name: use, or fahrenheit in a
// household that uses degrees Fahrenheit if it is set.
type renamedParam struct {
	use, fahrenheit string
}

// in is what to use in a household that uses unit.
func (r renamedParam) in(unit string) string {
	if unit == fahrenheit && r.fahrenheit != "" {
		return r.fahrenheit
	}
	return r.use
}
