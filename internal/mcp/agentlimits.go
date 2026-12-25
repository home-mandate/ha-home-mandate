// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/home-mandate/spec/evaluator"
)

// limitOut is one limit of the agent's mandate on a parameter, by the name and in the unit
// the agent uses in perform_action, the vocabulary's: hundredths of a degree in the
// household's unit, percent, kelvin.
type limitOut struct {
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
	// OneOf are the only values allowed (numbers or strings).
	OneOf []any `json:"one_of,omitempty"`
	// NoneOf are the values excluded (spec v0.2): every other value of the parameter is
	// allowed.
	NoneOf []any  `json:"none_of,omitempty"`
	Unit   string `json:"unit,omitempty"`
}

// agentLimits turns the limits of the allow rules that could allow an action (one map per
// rule, pdp.Snapshot.Limits) into limits of the parameters the agent gives, which have the
// same names and units. A rule limiting a value the agent cannot give in this household (a
// temperature in the other unit, or any while the unit is unknown) never applies and is
// left out; a rule without limits is an empty map.
func agentLimits(rules []map[string]evaluator.Limit, category, action, unit string) []map[string]limitOut {
	spec, _ := specFor(category, action, unit)
	var out []map[string]limitOut
	for _, rule := range rules {
		limits := map[string]limitOut{}
		usable := true
		for name, l := range rule {
			p, ok := spec.params[name]
			if !ok || p.unit != "" && p.unit != unit {
				usable = false
				break
			}
			lim := limitOut{Unit: unitLabel(p.paramRule), Min: asFloat(l.Min), Max: asFloat(l.Max)}
			if l.OneOf != nil {
				// A value the agent cannot give (none of the parameter's) is left out; a rule
				// without one never applies.
				if lim.OneOf = agentValues(p, l.OneOf); len(lim.OneOf) == 0 {
					usable = false
					break
				}
			}
			if l.NoneOf != nil {
				// Only values the agent can give are excluded; if none is, the agent may give
				// any value of the parameter.
				if lim.NoneOf = agentValues(p, l.NoneOf); len(lim.NoneOf) == 0 {
					continue
				}
			}
			limits[name] = lim
		}
		if usable {
			out = append(out, limits)
		}
	}
	return out
}

// agentValues are the values of a limit the agent can give: integers for an integer
// parameter in the order of the limit, permitted texts for a text, sorted.
func agentValues(p param, values []evaluator.Value) []any {
	var out []any
	var texts []string
	for _, v := range values {
		if n, ok := v.AsInteger(); ok && p.kind == kindInt {
			out = append(out, float64(n))
		}
		if s, ok := v.AsString(); ok && p.kind == kindEnum && slices.Contains(p.values, s) {
			texts = append(texts, s)
		}
	}
	slices.Sort(texts)
	for _, s := range texts {
		out = append(out, s)
	}
	return out
}

// asFloat is the limit v as JSON shows it; nil if it is not given.
func asFloat(v *int64) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

// unitLabel is the unit of a parameter in a limit: "0.01 °C" for hundredths of a degree,
// "%", "K"; none for a text.
func unitLabel(rule paramRule) string {
	if rule.scale == 100 {
		return "0.01 " + rule.symbol
	}
	return rule.symbol
}

// unlimited tells whether one of the rules allows the action with any value.
func unlimited(limits []map[string]limitOut) bool {
	for _, l := range limits {
		if len(l) == 0 {
			return true
		}
	}
	return false
}

// limitsText says in a refusal what the agent's mandate allows, e.g. "temperature 16 to
// 23 °C"; alternatives of several rules are joined with "or". Empty without limits.
func limitsText(limits []map[string]limitOut) string {
	var alternatives []string
	for _, rule := range limits {
		var parts []string
		for _, name := range slices.Sorted(maps.Keys(rule)) {
			l := rule[name]
			unit := ""
			switch {
			case strings.Contains(l.Unit, " "):
				unit = " (" + l.Unit + ")" // temperature 1600 to 2300 (0.01 °C)
			case l.Unit != "":
				unit = " " + l.Unit
			}
			switch {
			case l.OneOf != nil:
				parts = append(parts, name+" one of "+valuesText(l.OneOf)+unit)
			case l.NoneOf != nil:
				parts = append(parts, name+" except "+valuesText(l.NoneOf)+unit)
			case l.Min != nil && l.Max != nil:
				parts = append(parts, name+" "+formatNumber(*l.Min)+" to "+formatNumber(*l.Max)+unit)
			case l.Min != nil:
				parts = append(parts, name+" from "+formatNumber(*l.Min)+unit)
			case l.Max != nil:
				parts = append(parts, name+" up to "+formatNumber(*l.Max)+unit)
			}
		}
		if len(parts) > 0 {
			alternatives = append(alternatives, strings.Join(parts, " and "))
		}
	}
	return strings.Join(alternatives, " or ")
}

// valuesText lists values of a limit, numbers as formatNumber writes them.
func valuesText(values []any) string {
	items := make([]string, len(values))
	for i, v := range values {
		items[i] = fmt.Sprint(v)
		if f, ok := v.(float64); ok {
			items[i] = formatNumber(f)
		}
	}
	return strings.Join(items, ", ")
}

func formatNumber(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
