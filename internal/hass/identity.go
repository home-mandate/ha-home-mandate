// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// IdentitySource is what Identity reads of Home Assistant; *Client has it.
type IdentitySource interface {
	ListUsers(ctx context.Context) ([]AuthUser, error)
	GetStates(ctx context.Context) ([]State, error)
}

// Identity are Home Assistant's users and persons as the core's people
// (platform.Identity).
type Identity struct {
	src IdentitySource
	log *slog.Logger
}

var _ platform.Identity = Identity{}

// NewIdentity returns the people src reports; logger receives what was left out of the
// household (nothing is logged when nil).
func NewIdentity(src IdentitySource, logger *slog.Logger) Identity {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return Identity{src: src, log: logger}
}

// Identity returns the people of c, logging to c's logger.
func (c *Client) Identity() Identity { return NewIdentity(c, c.log) }

// Persons are the users of config/auth/list, in its order: administrators by
// AuthUser.IsAdmin, the users Home Assistant generated for itself as system accounts.
func (id Identity) Persons(ctx context.Context) ([]platform.Person, error) {
	users, err := id.src.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]platform.Person, 0, len(users))
	for _, u := range users {
		out = append(out, platform.Person{Subject: u.ID, Name: u.Name, Admin: u.IsAdmin(), Active: u.IsActive, System: u.SystemGenerated})
	}
	return out, nil
}

// HouseholdPersons are the persons (person.*) with a user, in the order of the states
// (one get_states), with their friendly name and their device trackers as devices, which
// Phones matches with the devices of the Companion App.
func (id Identity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	states, err := id.src.GetStates(ctx)
	if err != nil {
		return nil, err
	}
	out, left := householdOf(states)
	if left.invalid > 0 || left.overLimit > 0 {
		// Counts only: a tracker that is no reference of the contract's form is not logged.
		id.log.Warn("home assistant: device trackers of persons left out",
			"invalid", left.invalid, "over_limit", left.overLimit, "max_per_person", platform.MaxPersonDevices)
	}
	return out, nil
}

// leftOut counts the device trackers householdOf left out: invalid ones (no string, or
// no reference of the contract's form) and valid ones beyond platform.MaxPersonDevices.
type leftOut struct{ invalid, overLimit int }

// householdOf reads the persons of states: a user ID that is a non-empty string, a name
// that is a string, and the device trackers that are strings of the contract's form, the
// first platform.MaxPersonDevices of them. Whether the user counts is the core's decision.
func householdOf(states []State) ([]platform.HouseholdPerson, leftOut) {
	out := []platform.HouseholdPerson{}
	var left leftOut
	for _, st := range states {
		if !strings.HasPrefix(st.EntityID, "person.") {
			continue
		}
		user, _ := st.Attributes["user_id"].(string)
		if user == "" {
			continue
		}
		name, _ := st.Attributes["friendly_name"].(string)
		p := platform.HouseholdPerson{Subject: user, Name: name}
		trackers, _ := st.Attributes["device_trackers"].([]any)
		for _, t := range trackers {
			ref, ok := t.(string)
			switch {
			case !ok || !platform.ValidDeviceRef(ref):
				left.invalid++
			case len(p.Devices) == platform.MaxPersonDevices:
				left.overLimit++
			default:
				p.Devices = append(p.Devices, ref)
			}
		}
		out = append(out, p)
	}
	return out, left
}

// ingressUserHeader is where the Supervisor (Ingress) names the Home Assistant user of a
// request.
const ingressUserHeader = "X-Remote-User-Id"

// Ingress is Home Assistant's frontend in front of the UI (platform.Frontend): the
// Supervisor names the signed-in user in X-Remote-User-Id. Whether a request comes from
// the Supervisor is the core's check of the peer address, never this one.
type Ingress struct{}

var _ platform.Frontend = Ingress{}

// RequestUser returns the user of exactly one X-Remote-User-Id of the contract's form
// (platform.ValidSubject); anything else names nobody.
func (Ingress) RequestUser(r *http.Request) (string, bool) {
	values := r.Header.Values(ingressUserHeader)
	if len(values) != 1 || !platform.ValidSubject(values[0]) {
		return "", false
	}
	return values[0], true
}
