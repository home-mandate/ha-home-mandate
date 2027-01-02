// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"
)

// Limits of people.
const (
	// MaxSubjectLength bounds the subject of a person: 1 to 64 letters and digits of ASCII,
	// "_" and "-" (ValidSubject), the form of the user IDs of today's adapter and of the
	// approvers a mandate may name.
	MaxSubjectLength = 64
	// MaxPersonDevices bounds the devices of one person of the household (HouseholdPerson).
	MaxPersonDevices = 64
)

// Person is an account of the platform as the core sees it: who may administer the gateway
// and how a user is named. The adapter reports what the platform knows now; the core keeps
// it for a short time only.
type Person struct {
	// Subject is the platform's ID of the account (ValidSubject). Only meaningful within
	// its adapter.
	Subject string `json:"subject"`
	// Name is the account's name as the platform shows it, empty if it has none; untrusted
	// text.
	Name string `json:"name"`
	// Admin tells whether the account may administer the platform now; only an active one
	// can. It is the one rule of administrator rights for every way into the gateway.
	Admin bool `json:"admin"`
	// Active tells whether the account may sign in at all.
	Active bool `json:"active"`
	// System marks an account of the platform itself or of a service, never a person: it
	// is no approver and no other administrator. The core leaves its own account out of
	// the household and the other administrators as well (not out of its administrator
	// check), so the adapter need not know it.
	System bool `json:"system"`
}

// HouseholdPerson is a person of the household as the platform knows them apart from the
// accounts, e.g. Home Assistant's person.*: the people that can be approvers. The core leaves
// out one whose account is not in Identity.Persons, not active or a system account.
type HouseholdPerson struct {
	// Subject is the account the person signs in with (ValidSubject), that of a Person.
	Subject string `json:"subject"`
	// Name is the person's name, empty if the platform has none (the core then shows the
	// account's); untrusted text.
	Name string `json:"name"`
	// Devices are the adapter's references to the person's devices (ValidDeviceRef), at
	// most MaxPersonDevices, opaque to the core: the adapter's ChannelDirectory finds the
	// owners of its channels with them. An adapter that knows more, or references of
	// another form, reports the first valid ones and logs how many it left out.
	Devices []string `json:"devices"`
}

// Identity is how an adapter tells the core who the platform's people are. Persons lists
// every account; HouseholdPersons the people of the household, in the adapter's order, one
// entry per person (an account may have two). Neither includes a guess: an error means the
// platform could not be asked, and the core then counts nobody as an administrator. They
// may be called from any goroutine and must not call back into the core.
type Identity interface {
	Persons(ctx context.Context) ([]Person, error)
	HouseholdPersons(ctx context.Context) ([]HouseholdPerson, error)
}

// SignIn signs a human in with the platform's own sign-in, for an adapter that has one:
// SignInURL is the platform's page the browser is sent to, with the core's state; the
// platform sends the browser back to a callback of the core with the query parameters code
// and state, each once, the state unchanged, and the core hands the code to Complete. The
// address is the gateway's public one, from the adapter's settings, with the callback after
// it; an adapter never takes it from a request. Complete returns who signed in, at least
// Subject and Name; the adapter keeps
// no token of the human and ends the platform's session of the sign-in. Administrator
// rights are not taken from it: the core checks them with Identity.Persons, so that one
// rule holds everywhere. An error means nobody signed in. SignInURL answers at once,
// without asking the platform: the core sets it no time limit.
type SignIn interface {
	SignInURL(state string) string
	Complete(ctx context.Context, code string) (Person, error)
}

// Frontend is the platform's own interface when it serves the gateway's UI behind it, e.g.
// Home Assistant Ingress. RequestUser returns the subject of the account the platform
// names for a request, false if it names none or not exactly one valid subject. The core
// calls it only for requests from the address it trusts as the platform's proxy (its
// configuration); RequestUser does not check where a request came from. It answers at once
// from the request alone, without asking the platform: the core sets it no time limit.
type Frontend interface {
	RequestUser(r *http.Request) (subject string, ok bool)
}

// ErrInvalidPerson refuses a person or a person of the household.
var ErrInvalidPerson = errors.New("platform: invalid person")

// ValidSubject reports whether s is 1 to MaxSubjectLength letters or digits of ASCII, "_"
// or "-".
func ValidSubject(s string) bool {
	if s == "" || len(s) > MaxSubjectLength {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// CheckPerson returns nil if p has the shape of the contract, else ErrInvalidPerson wrapped
// with the field: a subject ValidSubject admits, a name of valid UTF-8 within MaxNameBytes
// or none, and administrator rights only for an active account.
func CheckPerson(p Person) error {
	field := ""
	switch {
	case !ValidSubject(p.Subject):
		field = "subject"
	case !ValidPersonName(p.Name):
		field = "name"
	case p.Admin && !p.Active:
		field = "admin"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidPerson, field)
}

// CheckHouseholdPerson returns nil if h has the shape of the contract, else
// ErrInvalidPerson wrapped with the field: a subject ValidSubject admits, a name of valid
// UTF-8 within MaxNameBytes or none, and at most MaxPersonDevices devices, each of
// printable ASCII without space within MaxIDLength.
func CheckHouseholdPerson(h HouseholdPerson) error {
	field := ""
	switch {
	case !ValidSubject(h.Subject):
		field = "subject"
	case !ValidPersonName(h.Name):
		field = "name"
	case !personDevices(h.Devices):
		field = "devices"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidPerson, field)
}

// ValidPersonName reports whether s is a name of a person: valid UTF-8 within
// MaxNameBytes, or none.
func ValidPersonName(s string) bool {
	return len(s) <= MaxNameBytes && utf8.ValidString(s)
}

// ValidDeviceRef reports whether ref is a reference to a device of a person of the
// household: printable ASCII without space within MaxIDLength.
func ValidDeviceRef(ref string) bool {
	return identifier(ref, MaxIDLength)
}

func personDevices(devices []string) bool {
	if len(devices) > MaxPersonDevices {
		return false
	}
	for _, d := range devices {
		if !ValidDeviceRef(d) {
			return false
		}
	}
	return true
}
