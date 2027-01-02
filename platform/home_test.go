// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func berlin() Home {
	return Home{TimeZone: "Europe/Berlin", Language: "de", Country: "DE", Units: map[string]string{UnitTemperature: "°C", "length": "km"}, Version: "2026.9.4"}
}

func TestCheckHomeTakesAHousehold(t *testing.T) {
	for name, h := range map[string]Home{
		"all":            berlin(),
		"only the zone":  {TimeZone: "UTC"},
		"three parts":    {TimeZone: "America/Argentina/Buenos_Aires", Language: "es-419"},
		"long language":  {TimeZone: "UTC", Language: strings.Repeat("a", MaxZoneLength)},
		"a long version": {TimeZone: "UTC", Version: strings.Repeat("ü", MaxVersionBytes/2)},
	} {
		got, rejected := CheckHome(h)
		if !reflect.DeepEqual(got, h) || len(rejected) != 0 {
			t.Errorf("%s: %+v, left out %v", name, got, rejected)
		}
	}
}

func TestCheckHomeLeavesOutWhatIsInvalid(t *testing.T) {
	many := map[string]string{}
	for i := range MaxUnits + 1 {
		many["q"+strconv.Itoa(i)] = "m"
	}
	for name, tc := range map[string]struct {
		change func(h *Home)
		field  string
	}{
		"no zone":           {func(h *Home) { h.TimeZone = "" }, HomeTimeZone},
		"zone of machine":   {func(h *Home) { h.TimeZone = "Local" }, HomeTimeZone},
		"unknown zone":      {func(h *Home) { h.TimeZone = "Europe/Atlantis" }, HomeTimeZone},
		"zone is a path":    {func(h *Home) { h.TimeZone = "../../etc/passwd" }, HomeTimeZone},
		"zone with a space": {func(h *Home) { h.TimeZone = "Europe/Berlin " }, HomeTimeZone},
		"zone too long":     {func(h *Home) { h.TimeZone = strings.Repeat("a", MaxZoneLength+1) }, HomeTimeZone},
		"language too long": {func(h *Home) { h.Language = strings.Repeat("a", MaxZoneLength+1) }, HomeLanguage},
		"language with LF":  {func(h *Home) { h.Language = "de\n" }, HomeLanguage},
		"country small":     {func(h *Home) { h.Country = "de" }, HomeCountry},
		"country with [":    {func(h *Home) { h.Country = "D[" }, HomeCountry},
		"country with @":    {func(h *Home) { h.Country = "@D" }, HomeCountry},
		"country of three":  {func(h *Home) { h.Country = "DEU" }, HomeCountry},
		"too many units":    {func(h *Home) { h.Units = many }, HomeUnits},
		"version too long":  {func(h *Home) { h.Version = strings.Repeat("1", MaxVersionBytes+1) }, HomeVersion},
		"version not UTF-8": {func(h *Home) { h.Version = "\xff" }, HomeVersion},
		"version with ESC":  {func(h *Home) { h.Version = "\x1b[2J" }, HomeVersion},
	} {
		h := berlin()
		tc.change(&h)
		got, rejected := CheckHome(h)
		if !slices.Equal(rejected, []string{tc.field}) {
			t.Errorf("%s: left out %v, want %s", name, rejected, tc.field)
		}
		want := berlin()
		switch tc.field {
		case HomeTimeZone:
			want.TimeZone = ""
		case HomeLanguage:
			want.Language = ""
		case HomeCountry:
			want.Country = ""
		case HomeUnits:
			want.Units = nil
		case HomeVersion:
			want.Version = ""
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want the rest as it was", name, got)
		}
	}
	if _, rejected := CheckHome(Home{TimeZone: "x", Language: " ", Country: "x", Units: map[string]string{"": "m"}, Version: "\n"}); !slices.Equal(rejected,
		[]string{HomeTimeZone, HomeLanguage, HomeCountry, HomeUnits, HomeVersion}) {
		t.Errorf("fields %v", rejected)
	}
}

func TestCheckHomeLeavesOutSingleUnits(t *testing.T) {
	h := berlin()
	h.Units = map[string]string{UnitTemperature: "°C", "a b": "m", "mass": "", "area": "m\u202e2", "length": strings.Repeat("m", MaxUnitBytes+1), "volume": "L"}
	got, rejected := CheckHome(h)
	if !maps.Equal(got.Units, map[string]string{UnitTemperature: "°C", "volume": "L"}) || !slices.Equal(rejected, []string{HomeUnits}) || got.TimeZone != "Europe/Berlin" {
		t.Errorf("%+v, left out %v", got, rejected)
	}
	full := map[string]string{}
	for i := range MaxUnits {
		full["q"+strconv.Itoa(i)] = "m"
	}
	h.Units = full
	got, rejected = CheckHome(h)
	if len(got.Units) != MaxUnits || len(rejected) != 0 {
		t.Errorf("%d units, left out %v", len(got.Units), rejected)
	}
	full["q0"] = "changed"
	if got.Units["q0"] != "m" {
		t.Error("the units are the adapter's own map")
	}
}

func TestCheckAccount(t *testing.T) {
	if err := CheckAccount(Account{Subject: "5e4d3c2b"}); err != nil {
		t.Error(err)
	}
	for _, s := range []string{"", "a b", strings.Repeat("a", MaxSubjectLength+1)} {
		if err := CheckAccount(Account{Subject: s}); !errors.Is(err, ErrInvalidAccount) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

type partsAdapter struct {
	Adapter
	name  string
	parts Parts
}

func (a partsAdapter) Name() string { return a.name }
func (a partsAdapter) Parts() Parts { return a.parts }

func TestCheckAdapterNamesTheMissingPart(t *testing.T) {
	type executor struct{ Executor }
	type identity struct{ Identity }
	whole := Parts{Executor: executor{}, Identity: identity{}}
	if p, err := CheckAdapter(partsAdapter{name: "hass", parts: whole}); err != nil || p.Executor == nil || p.Identity == nil {
		t.Errorf("%+v, %v", p, err)
	}
	for want, a := range map[string]Adapter{
		"none":                  nil,
		"name":                  partsAdapter{name: "a b", parts: whole},
		"knx has no executor":   partsAdapter{name: "knx", parts: Parts{Identity: identity{}}},
		"knx has no identity":   partsAdapter{name: "knx", parts: Parts{Executor: executor{}}},
		"incomplete adapter: n": partsAdapter{name: strings.Repeat("a", MaxTermLength+1), parts: whole},
		"adapter: name":         partsAdapter{name: "knx.tp", parts: whole}, // no source of a login either
	} {
		if _, err := CheckAdapter(a); !errors.Is(err, ErrIncompleteAdapter) || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
}

// The name is the source of the logins of an adapter's people, so what is no source is no name.
func TestValidAdapterName(t *testing.T) {
	for name, want := range map[string]bool{
		"hass": true, "knx-tp": true, "knx_tp": true, "KNX2": true, strings.Repeat("a", MaxTermLength): true,
		"": false, "knx.tp": false, "knx/tp": false, "knx tp": false, "knx:tp": false, "küche": false, "knx\n": false, strings.Repeat("a", MaxTermLength+1): false,
	} {
		if got := ValidAdapterName(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}
