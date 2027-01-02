// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"unicode"
	"unicode/utf8"
)

// Limits of the states. They bound what an adapter can make the core hold.
const (
	MaxReadings   = 32  // readings of one state
	MaxTextBytes  = 256 // text value of a reading, UTF-8
	MaxUnitBytes  = 32  // unit of a reading, UTF-8 without control or format characters
	MaxCapActions = 32  // actions in the caps of one state
	MaxModes      = 32  // modes of one action
	MaxParams     = 16  // parameters of one action
	MaxCapTerms   = 64  // modes and parameters of all actions of one state together
	MaxTermLength = 64  // name of a reading, an action, a mode or a parameter, printable ASCII without space
)

// Kind is the type of a value.
type Kind string

// The kinds of values.
const (
	KindBool   Kind = "bool"
	KindNumber Kind = "number"
	KindText   Kind = "text"
)

// Quality says how far a reading can be trusted.
type Quality string

// The qualities of a reading.
const (
	QualityReported Quality = "reported" // the device reported it
	QualityAssumed  Quality = "assumed"  // the platform assumes it, e.g. after its own command
	QualityUnknown  Quality = "unknown"  // nobody knows it; the reading has no value
)

// Value is one value: exactly the field of its Kind counts.
type Value struct {
	Kind   Kind    `json:"kind"`
	Bool   bool    `json:"bool"`
	Number float64 `json:"number"`
	Text   string  `json:"text"`
}

// Reading is one reading of a resource. With QualityUnknown it has no value (Kind "").
type Reading struct {
	Value   Value   `json:"value"`
	Quality Quality `json:"quality"`
	// Unit is the unit of a number as the platform reports it, e.g. "°C", "%" or "lx";
	// empty if none.
	Unit string `json:"unit"`
}

// ActionCap is what a resource can do with one action. Nil Modes or nil Params: any;
// non-nil: only these (an empty non-nil list: none). The core does not look at Params yet.
type ActionCap struct {
	Modes  []string `json:"modes"`
	Params []string `json:"params"`
}

// State is the state of one resource, in full: it replaces the one before.
type State struct {
	ID string `json:"id"`
	// Available is false while the platform cannot reach the device. Its reading "state" is
	// then one nobody knows (QualityUnknown), and so is every other whose last value may no
	// longer hold: a reading left as it was is shown as if it held now, and without a reading
	// "state" the core takes the device for one whose state nobody may read.
	Available bool `json:"available"`
	// Readings by name (ReadingKind).
	Readings map[string]Reading `json:"readings"`
	// Caps by action: nil = the platform reports nothing about what the resource can do
	// (the core then asks as before); non-nil: an action missing from it is one it cannot
	// do.
	Caps map[string]ActionCap `json:"caps"`
}

// StateUpdate carries new states of resources the directory has, in full, and the
// resources whose state the platform no longer has (Gone): they are no device until a
// state comes for them again.
type StateUpdate struct {
	States []State  `json:"states"`
	Gone   []string `json:"gone"`
}

// Vocabulary is what the core knows of the vocabulary (SPEC-v0 section 5).
type Vocabulary interface {
	// Category reports whether category is in the vocabulary.
	Category(category string) bool
	// Action reports whether category has action.
	Action(category, action string) bool
}

// Why a state, or a part of it, was left out.
const (
	RejectState   = "state"   // no resource of the directory, or too many readings; for Gone: no resource of the directory
	RejectReading = "reading" // a reading unknown, of the wrong kind or invalid; the others stay
	RejectCaps    = "caps"    // the caps invalid: the state keeps none (nil)
)

// ErrDuplicateState refuses a snapshot or a state update that names a resource twice.
var ErrDuplicateState = errors.New("platform: a state twice")

// commonReadings are the readings of every category.
var commonReadings = map[string]Kind{
	"state": KindText, // the state in one word, e.g. "on" or "locked" (KnownStates)
	"class": KindText, // what kind of device it is within its category, e.g. "dimmer"
}

// categoryReadings are the readings of one category, beyond commonReadings. Numbers are
// in the units of the vocabulary (SPEC-v0 section 5), not in the platform's scale: the
// adapter converts them, so the core knows no platform's scales. Temperatures are the
// exception: degrees in the household's unit, the unit with the reading.
var categoryReadings = map[string]map[string]Kind{
	"light": {
		"brightness":        KindNumber, // brightness in percent, 0 to 100 (not rounded)
		"color_mode":        KindText,   // the color mode it is in, e.g. "color_temp"
		"color_temp_kelvin": KindNumber, // color temperature in kelvin
	},
	"climate": {
		"action":              KindText,   // what it does now, e.g. "heating" or "idle"
		"current_temperature": KindNumber, // the temperature it measures
		"setpoint":            KindNumber, // the temperature it aims at
		"setpoint_low":        KindNumber, // the lower end of a range it keeps
		"setpoint_high":       KindNumber, // the upper end of a range it keeps
		"min_setpoint":        KindNumber, // the lowest setpoint it takes
		"max_setpoint":        KindNumber, // the highest setpoint it takes
	},
	"cover": {
		"position": KindNumber, // how far open, in percent
	},
	"gate": {
		"position": KindNumber, // how far open, in percent
	},
	"media": {
		"volume": KindNumber, // volume in percent, 0 to 100 (not rounded)
		"muted":  KindBool,   // whether it is muted
	},
}

// knownStates are the words of the reading "state" the gateway knows, per category.
var knownStates = map[string][]string{
	"light":   {"on", "off"},
	"switch":  {"on", "off"},
	"climate": {"off", "heat", "cool", "heat_cool", "auto", "dry", "fan_only"},
	"cover":   {"open", "opening", "closed", "closing", "stopped"},
	"gate":    {"open", "opening", "closed", "closing", "stopped"},
	"lock":    {"locked", "unlocked", "locking", "unlocking", "jammed", "open", "opening"},
	"alarm": {"disarmed", "armed_home", "armed_away", "armed_night", "armed_vacation", "armed_custom_bypass", "arming",
		"disarming", "pending", "triggered"},
	"media": {"off", "on", "idle", "standby", "playing", "paused", "buffering"},
}

// KnownStates returns the words the reading "state" has in category; none for a category
// whose state is free, such as a measured value. An adapter maps its platform's words to
// them. Another word is taken, but it is neither recorded with a request nor compared after a
// person approved it: an action that was carried out meanwhile is then carried out again.
// Agents see it, but of a climate device only if it is a mode of the action set_mode.
func KnownStates(category string) []string { return slices.Clone(knownStates[category]) }

// ReadingKind returns the kind of the reading name in category, and whether the gateway
// knows it. The gateway fixes the names, neutral and per category; an adapter maps its
// platform's data to them.
func ReadingKind(category, name string) (Kind, bool) {
	if kind, ok := commonReadings[name]; ok {
		return kind, true
	}
	kind, ok := categoryReadings[category][name]
	return kind, ok
}

// CheckStates returns the valid part of u, its states and Gone sorted by ID, and what it
// left out. categoryOf returns the category of a resource of the directory, false for an
// ID it does not have; a state of such a resource is left out, and so is such an ID in
// Gone (RejectState). The rules are those of Check: an update that names a resource twice,
// in States, in Gone or in both, or holds more than MaxResources states or more than
// MaxResources IDs in Gone, is refused as a whole. u is not changed, and the result shares
// nothing with it.
func CheckStates(u StateUpdate, categoryOf func(id string) (string, bool), v Vocabulary) (StateUpdate, []Rejection, error) {
	if err := uniqueStates(u.States); err != nil {
		return StateUpdate{}, nil, err
	}
	if err := uniqueGone(u.Gone, u.States); err != nil {
		return StateUpdate{}, nil, err
	}
	states, rejected := checkStates(u.States, categoryOf, v)
	gone := make([]string, 0, len(u.Gone))
	for _, id := range u.Gone {
		if _, ok := categoryOf(id); !ok {
			rejected = append(rejected, Rejection{ID: echo(id), Code: RejectState})
			continue
		}
		gone = append(gone, id)
	}
	slices.Sort(gone)
	slices.SortFunc(rejected, compareRejections)
	// Two long unknown IDs can be echoed alike: one rejection for both.
	return StateUpdate{States: states, Gone: gone}, slices.Compact(rejected), nil
}

// uniqueGone returns ErrTooLarge for more than MaxResources IDs in gone and
// ErrDuplicateState for an ID named twice in gone or also in states.
func uniqueGone(gone []string, states []State) error {
	if len(gone) > MaxResources {
		return ErrTooLarge
	}
	ids := make(map[string]bool, len(gone)+len(states))
	for _, st := range states {
		ids[st.ID] = true
	}
	for _, id := range gone {
		if ids[id] {
			return fmt.Errorf("%w: %q", ErrDuplicateState, echo(id))
		}
		ids[id] = true
	}
	return nil
}

// uniqueStates returns ErrTooLarge for more than MaxResources states and
// ErrDuplicateState for an ID named twice.
func uniqueStates(states []State) error {
	if len(states) > MaxResources {
		return ErrTooLarge
	}
	ids := make(map[string]bool, len(states))
	for _, st := range states {
		if ids[st.ID] {
			return fmt.Errorf("%w: %q", ErrDuplicateState, echo(st.ID))
		}
		ids[st.ID] = true
	}
	return nil
}

// checkStates returns the valid part of states, sorted by ID, and what it left out, at
// most one rejection per ID and code.
func checkStates(states []State, categoryOf func(string) (string, bool), v Vocabulary) ([]State, []Rejection) {
	out := make([]State, 0, len(states))
	seen := make(map[Rejection]bool)
	var rejected []Rejection
	reject := func(id, code string) {
		r := Rejection{ID: echo(id), Code: code}
		if !seen[r] {
			seen[r] = true
			rejected = append(rejected, r)
		}
	}
	for _, st := range states {
		category, ok := categoryOf(st.ID)
		if !ok || len(st.Readings) > MaxReadings {
			reject(st.ID, RejectState)
			continue
		}
		kept, codes := checkState(st, category, v)
		for _, code := range codes {
			reject(st.ID, code)
		}
		out = append(out, kept)
	}
	slices.SortFunc(out, func(a, b State) int { return cmp.Compare(a.ID, b.ID) })
	return out, rejected
}

// checkState returns the valid part of st, a resource of category, and the codes of
// what it left out.
func checkState(st State, category string, v Vocabulary) (State, []string) {
	out := State{ID: st.ID, Available: st.Available}
	var codes []string
	if st.Readings != nil {
		out.Readings = make(map[string]Reading, len(st.Readings))
		dropped := false
		for n, r := range st.Readings {
			if kept, ok := checkReading(category, n, r); ok {
				out.Readings[n] = kept
			} else {
				dropped = true
			}
		}
		if dropped {
			codes = append(codes, RejectReading)
		}
	}
	caps, ok := checkCaps(st.Caps, category, v)
	if !ok {
		codes = append(codes, RejectCaps)
	}
	out.Caps = caps
	return out, codes
}

// checkReading returns r with only the field of its kind set, and whether it is a valid
// reading name of category.
func checkReading(category, name string, r Reading) (Reading, bool) {
	kind, known := ReadingKind(category, name)
	switch {
	case !known || !unit(r.Unit):
		return Reading{}, false
	case r.Quality == QualityUnknown:
		return Reading{Quality: QualityUnknown, Unit: r.Unit}, r.Value.Kind == ""
	case r.Quality != QualityReported && r.Quality != QualityAssumed, r.Value.Kind != kind:
		return Reading{}, false
	}
	out := Reading{Value: Value{Kind: kind}, Quality: r.Quality, Unit: r.Unit}
	switch kind {
	case KindNumber:
		out.Value.Number = r.Value.Number
		return out, !math.IsNaN(r.Value.Number) && !math.IsInf(r.Value.Number, 0)
	case KindText:
		out.Value.Text = r.Value.Text
		return out, len(r.Value.Text) <= MaxTextBytes && printable(r.Value.Text)
	default:
		out.Value.Bool = r.Value.Bool
		return out, true
	}
}

// unit reports whether s is printable UTF-8 of at most MaxUnitBytes.
func unit(s string) bool {
	return len(s) <= MaxUnitBytes && printable(s)
}

// printable reports whether s is UTF-8 without control characters, format characters
// (bidirectional overrides, zero-width characters) and line or paragraph separators: text
// of a reading may reach people and agents, and must not reorder, hide or break what
// they see around it.
func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	return true
}

// checkCaps returns a copy of caps, or nil and false if anything in it is invalid: an
// action category does not have, a mode or parameter that is no identifier or named twice
// in its list, a list over its limit, or more than MaxCapTerms modes and parameters in all. Dropping all of them is safe: caps only keep people from being asked
// for what a device cannot do; whether an action is allowed the core decides regardless,
// and without caps it asks as before.
func checkCaps(caps map[string]ActionCap, category string, v Vocabulary) (map[string]ActionCap, bool) {
	if caps == nil {
		return nil, true
	}
	if len(caps) > MaxCapActions {
		return nil, false
	}
	terms := 0
	for action, c := range caps {
		terms += len(c.Modes) + len(c.Params)
		if terms > MaxCapTerms || !identifier(action, MaxTermLength) || !v.Action(category, action) ||
			!termList(c.Modes, MaxModes) || !termList(c.Params, MaxParams) {
			return nil, false
		}
	}
	return cloneCaps(caps), true
}

// termList reports whether list holds at most limit different identifiers of up to
// MaxTermLength.
func termList(list []string, limit int) bool {
	if len(list) > limit {
		return false
	}
	seen := make(map[string]bool, len(list))
	for _, t := range list {
		if seen[t] || !identifier(t, MaxTermLength) {
			return false
		}
		seen[t] = true
	}
	return true
}

// cloneState returns a copy of st that shares no map or slice with it; nil stays nil.
func cloneState(st State) State {
	st.Readings = maps.Clone(st.Readings)
	st.Caps = cloneCaps(st.Caps)
	return st
}

// cloneCaps returns a copy of caps that shares no map or slice with it; nil stays nil,
// and so do nil lists.
func cloneCaps(caps map[string]ActionCap) map[string]ActionCap {
	if caps == nil {
		return nil
	}
	out := make(map[string]ActionCap, len(caps))
	for a, c := range caps {
		out[a] = ActionCap{Modes: slices.Clone(c.Modes), Params: slices.Clone(c.Params)}
	}
	return out
}

// compareRejections orders rejections by ID, then by code.
func compareRejections(a, b Rejection) int {
	return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Code, b.Code))
}
