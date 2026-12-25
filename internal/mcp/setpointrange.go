// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"maps"
	"math/big"
	"slices"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The readings of a thermostat that bound the setpoints it takes, in the household's unit.
const (
	readingMinSetpoint = "min_setpoint"
	readingMaxSetpoint = "max_setpoint"
)

// stepsPerDegree are the steps of the vocabulary in one degree: hundredths.
const stepsPerDegree = 100

// deviceParameters are the parameters of the evaluation of action on dev (requestParameters),
// checked also against the thermostat's own setpoint range (checkSetpointRange): nil with
// the error of either, as for any parameter refused before the decision.
func deviceParameters(dev catalog.Device, action string, params map[string]any, temperatureUnit string) (map[string]evaluator.Value, error) {
	parameters, err := requestParameters(dev.Category, action, params, temperatureUnit)
	if err != nil {
		return nil, err
	}
	if err := checkSetpointRange(dev.Category, action, parameters, dev.Readings, temperatureUnit); err != nil {
		return nil, err
	}
	return parameters, nil
}

// checkSetpointRange refuses a temperature of set_temperature outside the thermostat's own
// setpoint range, before the decision: an agent that sends 21 for 21 °C would otherwise set
// 0.21 °C, which the vocabulary's range of temperatures takes. The range is that of the
// readings min_setpoint and max_setpoint in the household's unit, in hundredths: the
// minimum rounded up, the maximum rounded down, so that nothing outside the device's range
// passes. Without both readings in that unit nothing more is checked (the vocabulary's
// range applies, as before). parameters are those requestParameters returned, so a
// temperature is within the vocabulary's range; they are checked in the order of their
// names, so that the answer is always the same. A whole number of degrees inside the range
// gets the hint that the unit is hundredths.
func checkSetpointRange(category, action string, parameters map[string]evaluator.Value, readings map[string]platform.Reading, unit string) error {
	if category != "climate" || action != "set_temperature" {
		return nil
	}
	low, high, ok := setpointRange(readings, unit)
	if !ok {
		return nil
	}
	declared := vocabulary[category][action].params
	for _, name := range slices.Sorted(maps.Keys(parameters)) {
		n, isInteger := parameters[name].AsInteger()
		p := declared[name]
		if !isInteger || p.unit == "" || n >= low && n <= high {
			continue
		}
		msg := fmt.Sprintf(msgDeviceRange, name, n, low, high, p.symbol)
		if degrees := n * stepsPerDegree; degrees >= low && degrees <= high {
			msg += fmt.Sprintf(msgDeviceRangeWhole, n, p.symbol, degrees)
		}
		return fmt.Errorf("%w: %s", errInvalidParams, msg)
	}
	return nil
}

// setpointRange is the thermostat's setpoint range in hundredths of unit, and whether it is
// known: both bounds are finite numbers in unit, the minimum not above the maximum.
func setpointRange(readings map[string]platform.Reading, unit string) (low, high int64, ok bool) {
	min, okMin := setpointBound(readings[readingMinSetpoint], unit)
	max, okMax := setpointBound(readings[readingMaxSetpoint], unit)
	if !okMin || !okMax || min > max {
		return 0, 0, false
	}
	low, okLow := hundredthsOf(min, true)
	high, okHigh := hundredthsOf(max, false)
	return low, high, okLow && okHigh
}

// setpointBound is the number of a bound reading in unit, and whether it has one; a number
// that is not finite is refused by hundredthsOf.
func setpointBound(r platform.Reading, unit string) (float64, bool) {
	if r.Value.Kind != platform.KindNumber || r.Unit != unit {
		return 0, false
	}
	return r.Value.Number, true
}

// hundredthsOf is x in whole hundredths by its shortest decimal form, rounded up or down,
// and whether that is an integer of the vocabulary (at most 2^53 - 1 in magnitude).
func hundredthsOf(x float64, up bool) (int64, bool) {
	text, ok := decimalText(x)
	if !ok {
		return 0, false
	}
	r, _ := new(big.Rat).SetString(text) // a JSON number (decimalText) always is one
	r.Mul(r, big.NewRat(stepsPerDegree, 1))
	if up {
		r.Neg(r)
	}
	// Euclidean division by the positive denominator rounds down.
	n := new(big.Int).Div(r.Num(), r.Denom())
	if up {
		n.Neg(n)
	}
	if !n.IsInt64() || n.Int64() > maxExactInteger || n.Int64() < -maxExactInteger {
		return 0, false
	}
	return n.Int64(), true
}
