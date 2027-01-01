// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"maps"
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The devices of a new house.
const (
	HallLamp     = "hall/lamp"
	KitchenLamp  = "kitchen/lamp"
	FrontDoor    = "hall/front_door"
	GarageDoor   = "garage/door"
	Blind        = "living/blind"
	Thermostat   = "living/thermostat"
	PorchCamera  = "porch/camera"
	LivingPlayer = "living/player"
)

// The categories of the devices, as the vocabulary of the specification names them.
const (
	light   = "light"
	lock    = "lock"
	gate    = "gate"
	cover   = "cover"
	climate = "climate"
	camera  = "camera"
	media   = "media"
)

const (
	celsius = "°C"
	percent = "%"
	kelvin  = "K"
	// The setpoints the thermostat takes, in °C.
	minSetpoint, maxSetpoint = 5, 30
	// The color temperatures the lamps take.
	minKelvin, maxKelvin = 2000, 6500
	// perDegree is how many steps of a temperature parameter make one degree.
	perDegree = 100
	full      = 100
)

// device is a device with its state now.
type device struct {
	platform.Resource
	state       string
	class       string
	numbers     map[string]quantity
	texts       map[string]string
	flags       map[string]bool
	unavailable bool
}

type quantity struct {
	value float64
	unit  string
}

// areas of a new house.
func areas() []platform.Area {
	return []platform.Area{
		{ID: "ground", Name: "Ground floor", Floor: true},
		{ID: "garage", Name: "Garage"},
		{ID: "hall", Name: "Hall", Parent: "ground"},
		{ID: "kitchen", Name: "Kitchen", Parent: "ground"},
		{ID: "living", Name: "Living room", Parent: "ground"},
		{ID: "porch", Name: "Porch"},
	}
}

// devices of a new house.
func devices() []*device {
	above := map[string]string{}
	for _, a := range areas() {
		above[a.ID] = a.Parent
	}
	resource := func(id, name, category, room string) platform.Resource {
		r := platform.Resource{ID: id, Identity: "house-" + category + "-" + room, Name: name, Category: category}
		for area := room; area != ""; area = above[area] {
			r.Areas = append(r.Areas, area)
		}
		return r
	}
	return []*device{
		{Resource: resource(HallLamp, "Hall lamp", light, "hall"), state: "off"},
		{Resource: resource(KitchenLamp, "Kitchen lamp", light, "kitchen"), state: "off"},
		{Resource: resource(FrontDoor, "Front door", lock, "hall"), state: "locked"},
		{Resource: resource(GarageDoor, "Garage door", gate, "garage"), state: "closed", class: "garage",
			numbers: map[string]quantity{"position": {0, percent}}},
		{Resource: resource(Blind, "Blind", cover, "living"), state: "closed", class: "blind",
			numbers: map[string]quantity{"position": {0, percent}}},
		{Resource: resource(Thermostat, "Thermostat", climate, "living"), state: "heat", texts: map[string]string{"action": "idle"},
			numbers: map[string]quantity{"current_temperature": {20.5, celsius}, "setpoint": {20, celsius},
				"min_setpoint": {minSetpoint, celsius}, "max_setpoint": {maxSetpoint, celsius}}},
		{Resource: resource(PorchCamera, "Porch camera", camera, "porch"), state: "idle"},
		{Resource: resource(LivingPlayer, "Player", media, "living"), state: "paused", flags: map[string]bool{"muted": false},
			numbers: map[string]quantity{"volume": {30, percent}}},
	}
}

// capabilities are what the devices of each category can do: the vocabulary of the house.
var capabilities = map[string]map[string]platform.ActionCap{
	light:   {"read": {}, "turn_on": {}, "turn_off": {}, "set": {Modes: []string{"brightness", "color_temp"}}},
	lock:    {"read": {}, "lock": {}, "unlock": {}},
	gate:    {"read": {}, "open": {}, "close": {}},
	cover:   {"read": {}, "open": {}, "close": {}, "stop": {}, "set_position": {}},
	climate: {"read": {}, "set_temperature": {Modes: []string{"setpoint"}}, "set_mode": {Modes: []string{"off", "heat"}}},
	camera:  {"read": {}},
	media:   {"read": {}, "turn_on": {}, "turn_off": {}, "play": {}, "pause": {}, "set_volume": {}},
}

// vocabulary are the categories and actions of the house (platform.Vocabulary).
type vocabulary struct{}

func (vocabulary) Category(category string) bool { return capabilities[category] != nil }

func (vocabulary) Action(category, action string) bool {
	_, ok := capabilities[category][action]
	return ok
}

// report is the state of d as the house reports it, sharing nothing with d.
func (d *device) report() platform.State {
	st := platform.State{ID: d.ID, Available: !d.unavailable, Readings: map[string]platform.Reading{}, Caps: map[string]platform.ActionCap{}}
	for action, c := range capabilities[d.Category] {
		st.Caps[action] = platform.ActionCap{Modes: slices.Clone(c.Modes), Params: slices.Clone(c.Params)}
	}
	if d.unavailable {
		// Nobody knows the state; without a reading of it the core takes it for one that
		// nobody may read.
		st.Readings["state"] = platform.Reading{Quality: platform.QualityUnknown}
		return st
	}
	reported := func(name string, v platform.Value, unit string) {
		st.Readings[name] = platform.Reading{Value: v, Quality: platform.QualityReported, Unit: unit}
	}
	reported("state", platform.Value{Kind: platform.KindText, Text: d.state}, "")
	if d.class != "" {
		reported("class", platform.Value{Kind: platform.KindText, Text: d.class}, "")
	}
	for name, q := range d.numbers {
		reported(name, platform.Value{Kind: platform.KindNumber, Number: q.value}, q.unit)
	}
	for name, text := range d.texts {
		reported(name, platform.Value{Kind: platform.KindText, Text: text}, "")
	}
	for name, on := range d.flags {
		reported(name, platform.Value{Kind: platform.KindBool, Bool: on}, "")
	}
	return st
}

// resource is a copy of the directory entry of d.
func (d *device) resource() platform.Resource {
	r := d.Resource
	r.Areas = slices.Clone(r.Areas)
	return r
}

// set gives d the number value under name.
func (d *device) set(name string, value float64, unit string) {
	next := maps.Clone(d.numbers)
	if next == nil {
		next = map[string]quantity{}
	}
	next[name] = quantity{value, unit}
	d.numbers = next
}

// unset takes the readings names from d.
func (d *device) unset(names ...string) {
	next := maps.Clone(d.numbers)
	for _, name := range names {
		delete(next, name)
	}
	d.numbers = next
}
