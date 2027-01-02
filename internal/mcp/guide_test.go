// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	specvocabulary "github.com/home-mandate/spec/vocabulary"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The tables of docs/adapters.md tell the author of an adapter which categories, actions,
// words and parameters there are. They say what this package does, in both directions:
// nothing is missing, and nothing is there that the gateway does not have.

const adapterGuide = "../../docs/adapters.md"

var quoted = regexp.MustCompile("`([^`]+)`")

// quotedIn returns what cell has in backquotes.
func quotedIn(cell string) []string {
	var out []string
	for _, m := range quoted.FindAllStringSubmatch(cell, -1) {
		out = append(out, m[1])
	}
	return out
}

// names is quotedIn, sorted.
func names(cell string) []string { return slices.Sorted(slices.Values(quotedIn(cell))) }

// rows returns the cells of the table in text that begins with the line header.
func rows(text, header string) [][]string {
	_, rest, found := strings.Cut(text, header+"\n")
	if !found {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(rest, "\n")[1:] { // after the line of dashes
		if !strings.HasPrefix(line, "|") {
			break
		}
		out = append(out, strings.Split(strings.Trim(line, "|"), "|"))
	}
	return out
}

// guideFaults returns what the tables of text say otherwise than this package.
func guideFaults(text string) []string {
	var wrong []string
	fault := func(format string, args ...any) { wrong = append(wrong, fmt.Sprintf(format, args...)) }
	same := func(what string, got, want []string) {
		if slices.Sort(want); !slices.Equal(got, want) {
			fault("%s: %q, want %q", what, got, want)
		}
	}

	told := map[string]bool{}
	for _, row := range rows(text, "| Category | For | Actions | Words of `state` |") {
		category := strings.Join(names(row[0]), " ")
		told[category] = true
		var actions []string
		for action, spec := range vocabulary[category] {
			if spec.executable {
				actions = append(actions, action)
			}
		}
		same("actions of "+category, names(row[2]), actions)
		same("words of "+category, names(row[3]), platform.KnownStates(category))
	}
	same("categories", slices.Sorted(maps.Keys(told)), slices.Collect(maps.Keys(vocabulary)))

	params := map[string]bool{}
	for _, row := range rows(text, "| Action | Parameter | Values | Unit |") {
		of := quoted.FindAllStringSubmatch(row[0], -1)
		if len(of) != 2 {
			fault("no action: %q", row[0])
			continue
		}
		category, action := of[0][1], of[1][1]
		for _, name := range names(row[1]) {
			p, ok := vocabulary[category][action].params[name]
			key := category + "." + action + "." + name
			params[key] = true
			switch {
			case !ok:
				fault("%s does not exist", key)
			case p.kind == kindEnum:
				same("values of "+key, names(row[2]), slices.Clone(p.values))
			case strings.TrimSpace(row[2]) != fmt.Sprintf("%d to %d", p.min, p.max):
				fault("range of %s: %s, want %d to %d", key, row[2], p.min, p.max)
			case p.scale == 100 != strings.Contains(row[3], "hundredths"),
				strings.Contains(row[3], "Celsius") != (p.scale == 100 && !strings.HasSuffix(name, "_f")),
				strings.Contains(row[3], "Fahrenheit") != strings.HasSuffix(name, "_f"):
				fault("unit of %s: %s", key, row[3])
			}
		}
	}
	var all []string
	for category, actions := range vocabulary {
		for action, spec := range actions {
			for name := range spec.params {
				all = append(all, category+"."+action+"."+name)
			}
		}
	}
	same("parameters", slices.Sorted(maps.Keys(params)), all)

	for _, f := range capsFaults(text) {
		wrong = append(wrong, f)
	}

	same("categories not served", names(between(text, "- **Not served yet:**", ". ")), notServed())
	return wrong
}

// capsFaults returns what the table of Modes in text says otherwise than canDo: an action of
// it takes what the named modes allow and nothing else, and no other action looks at them.
func capsFaults(text string) []string {
	var wrong []string
	fault := func(format string, args ...any) { wrong = append(wrong, fmt.Sprintf(format, args...)) }
	modes := map[string][]string{}
	for _, row := range rows(text, "| Action | `Modes` |") {
		modes[strings.Join(quotedIn(row[0]), ".")] = quotedIn(row[1])
	}
	var looked []string
	for category, actions := range vocabulary {
		for action, spec := range actions {
			if spec.executable && !canDo(category, action, plannedCall{Params: map[string]any{"mode": "x", "brightness": int64(1)}},
				map[string]platform.ActionCap{action: {Modes: []string{}}}) {
				looked = append(looked, category+"."+action)
			}
		}
	}
	slices.Sort(looked)
	if got := slices.Sorted(maps.Keys(modes)); !slices.Equal(got, looked) {
		fault("actions with modes: %q, want %q", got, looked)
	}
	can := func(action, mode, param string) bool {
		category, name, _ := strings.Cut(action, ".")
		return canDo(category, name, plannedCall{Params: map[string]any{param: int64(1)}}, map[string]platform.ActionCap{name: {Modes: []string{mode}}})
	}
	light, setpoint := modes["light.set"], modes["climate.set_temperature"]
	// The last one of each is that of the second parameter.
	if n := len(light); n < 2 || !can("light.set", light[n-1], "color_temp_kelvin") {
		fault("modes for the color temperature: %q", light)
	} else if got := slices.Clone(light[:n-1]); !sameSet(got, brightnessModes) {
		fault("modes for the brightness: %q, want %q", got, brightnessModes)
	}
	if len(setpoint) != 2 || !can("climate.set_temperature", setpoint[0], "temperature") || !can("climate.set_temperature", setpoint[1], "temperature_low") {
		fault("modes for the temperature: %q", setpoint)
	}
	return wrong
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// between returns the part of text from start to end, empty without start.
func between(text, start, end string) string {
	_, rest, _ := strings.Cut(text, start)
	part, _, _ := strings.Cut(rest, end)
	return part
}

// notServed are the categories of the specification's vocabulary this package has not.
func notServed() []string {
	var doc struct {
		Categories map[string]json.RawMessage `json:"categories"`
	}
	if err := json.Unmarshal(specvocabulary.V0(), &doc); err != nil {
		panic(err)
	}
	maps.DeleteFunc(doc.Categories, func(category string, _ json.RawMessage) bool { _, ok := vocabulary[category]; return ok })
	return slices.Collect(maps.Keys(doc.Categories))
}

func TestTheGuideForAdaptersHasTheVocabulary(t *testing.T) {
	data, err := os.ReadFile(adapterGuide)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, f := range guideFaults(text) {
		t.Error(f)
	}
	// The same look finds what is wrong.
	for name, change := range map[string][2]string{
		"an action left out":       {"`close`, `stop`, `set_position`", "`close`, `stop`"},
		"an action too many":       {"`turn_on`, `turn_off`, `set` |", "`turn_on`, `turn_off`, `set`, `dim` |"},
		"a word left out":          {", `jammed`", ""},
		"another word":             {"`disarmed`, `armed_home`", "`off`, `armed_home`"},
		"another range":            {"1000 to 12000", "2000 to 6500"},
		"a parameter left out":     {"`temperature`, `temperature_low`, ", "`temperature`, "},
		"degrees, not hundredths":  {"**hundredths** of a degree Celsius", "degrees Celsius"},
		"Celsius for Fahrenheit":   {"**hundredths** of a degree Fahrenheit", "**hundredths** of a degree Celsius"},
		"Fahrenheit for Celsius":   {"**hundredths** of a degree Celsius", "**hundredths** of a degree Fahrenheit"},
		"a color mode left out":    {"`rgbww`, ", ""},
		"a color mode too many":    {"`rgbww`, ", "`rgbww`, `rgbx`, "},
		"another mode for a range": {"`setpoint_range` for", "`range` for"},
		"no row for arming":        {"| `alarm`, `arm` | The modes", "| `alarm`, `disarm` | The modes"},
		"a mode left out":          {", `custom_bypass` |", " |"},
		"a category left out":      {"| `scene` | Scenes |", "| scene | Scenes |"},
		"served after all":         {"`fan`, `valve`", "`valve`"},
	} {
		changed := strings.Replace(text, change[0], change[1], 1)
		if changed == text {
			t.Errorf("%s: %q is not in the guide", name, change[0])
		} else if len(guideFaults(changed)) == 0 {
			t.Errorf("%s: nobody notices", name)
		}
	}
}
