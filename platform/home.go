// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Limits of the household's facts (Home).
const (
	MaxZoneLength     = 64 // time zone and language, printable ASCII without space
	MaxUnits          = 32 // units of the household
	MaxVersionBytes   = 64 // version of the platform, UTF-8 without control or format characters
	countryCodeLength = 2  // ISO 3166-1 alpha-2
)

// localZone is a name time.LoadLocation takes for the zone of the machine: the household's
// zone is never guessed from it.
const localZone = "Local"

// UnitTemperature is the quantity of Home.Units the core reads: "°C" or "°F".
const UnitTemperature = "temperature"

// Home are the facts of the household the core needs, as the platform is set up.
type Home struct {
	// TimeZone is the household's time zone, a name of the IANA database, e.g.
	// "Europe/Berlin": the time conditions of the mandates are read in it. While it is
	// unknown nothing is decided.
	TimeZone string `json:"time_zone"`
	// Language is the household's language as a BCP 47 tag, e.g. "de"; empty if unknown.
	Language string `json:"language"`
	// Country is the household's country, ISO 3166-1 alpha-2 in capitals; empty if unknown.
	Country string `json:"country"`
	// Units are the units of the platform's numbers by quantity (UnitTemperature). Without
	// one for temperatures, requests with a temperature are unavailable.
	Units map[string]string `json:"units"`
	// Version is the platform's version as it names it; empty if unknown.
	Version string `json:"version"`
}

// Account is the gateway's own account on the platform. It never approves, and it is
// left out of the household. While it is unknown nothing is decided.
type Account struct {
	Subject string `json:"subject"` // ValidSubject
}

// ErrInvalidAccount refuses an Account.
var ErrInvalidAccount = errors.New("platform: invalid account")

// The fields of Home as CheckHome names them.
const (
	HomeTimeZone = "time_zone"
	HomeLanguage = "language"
	HomeCountry  = "country"
	HomeUnits    = "units"
	HomeVersion  = "version"
)

// CheckHome returns the valid part of h and the fields it left out (Home…), in the order
// above; what is left out is empty. A time zone must be one this process knows: a program with
// the package server brings the list along (time/tzdata), so that it does not depend on the
// system's; the tests of an adapter import it themselves if theirs may have none. A language
// has at most MaxZoneLength printable ASCII characters without space; a country two capital
// letters; a version at most MaxVersionBytes. Of the units, each with an invalid quantity
// or unit is left out on its own, all of them if there are more than MaxUnits. Only the time
// zone may not be empty.
func CheckHome(h Home) (Home, []string) {
	var out Home
	var rejected []string
	take := func(field string, ok bool, fn func()) {
		if ok {
			fn()
			return
		}
		rejected = append(rejected, field)
	}
	take(HomeTimeZone, timeZone(h.TimeZone), func() { out.TimeZone = h.TimeZone })
	take(HomeLanguage, h.Language == "" || identifier(h.Language, MaxZoneLength), func() { out.Language = h.Language })
	take(HomeCountry, h.Country == "" || country(h.Country), func() { out.Country = h.Country })
	units, ok := checkUnits(h.Units)
	out.Units = units
	take(HomeUnits, ok, func() {})
	take(HomeVersion, len(h.Version) <= MaxVersionBytes && printable(h.Version), func() { out.Version = h.Version })
	return out, rejected
}

// CheckAccount returns nil if a has a valid subject, else ErrInvalidAccount.
func CheckAccount(a Account) error {
	if !ValidSubject(a.Subject) {
		return fmt.Errorf("%w: subject", ErrInvalidAccount)
	}
	return nil
}

// timeZone reports whether s names a time zone this process knows.
func timeZone(s string) bool {
	if !identifier(s, MaxZoneLength) || s == localZone {
		return false
	}
	_, err := time.LoadLocation(s)
	return err == nil
}

func country(s string) bool {
	return len(s) == countryCodeLength && !slices.ContainsFunc([]byte(s), func(c byte) bool { return c < 'A' || c > 'Z' })
}

// checkUnits returns a copy of the valid units and whether every one is.
func checkUnits(units map[string]string) (map[string]string, bool) {
	if len(units) > MaxUnits {
		return nil, false
	}
	var out map[string]string
	for quantity, u := range units {
		if !identifier(quantity, MaxTermLength) || u == "" || !unit(u) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(units))
		}
		out[quantity] = u
	}
	return out, len(out) == len(units)
}
