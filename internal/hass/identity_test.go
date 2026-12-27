// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// identityHousehold is what Home Assistant reports of a household's users and persons.
type identityHousehold struct {
	*phoneHousehold
	users []AuthUser
}

func (h *identityHousehold) ListUsers(context.Context) ([]AuthUser, error) {
	return h.users, h.call("users")
}

func newIdentityHousehold() *identityHousehold {
	return &identityHousehold{phoneHousehold: newPhoneHousehold(), users: []AuthUser{
		{ID: "markus", Name: "Markus", IsOwner: true, IsActive: true, GroupIDs: []string{"system-users"}},
		{ID: "anna", Name: "Anna", IsActive: true, GroupIDs: []string{"system-admin"}},
		{ID: "gast", Name: "Gast", IsActive: true, GroupIDs: []string{"system-users"}},
		{ID: "former", Name: "Former owner", IsOwner: true, IsActive: false, GroupIDs: []string{"system-admin"}},
		{ID: "supervisor", Name: "Supervisor", IsActive: true, SystemGenerated: true, GroupIDs: []string{"system-admin"}},
		{ID: "hm", Name: "Home-Mandate", IsActive: true, GroupIDs: []string{"system-admin"}},
	}}
}

// The persons are config/auth/list under the one rule of administrator rights: active, and
// the owner or in system-admin (AuthUser.IsAdmin). Home Assistant's own is_admin, which
// counts a deactivated owner, plays no part.
func TestIdentityPersons(t *testing.T) {
	h := newIdentityHousehold()
	got, err := NewIdentity(h, nil).Persons(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []platform.Person{
		{Subject: "markus", Name: "Markus", Admin: true, Active: true},
		{Subject: "anna", Name: "Anna", Admin: true, Active: true},
		{Subject: "gast", Name: "Gast", Active: true},
		{Subject: "former", Name: "Former owner"},
		{Subject: "supervisor", Name: "Supervisor", Admin: true, Active: true, System: true},
		{Subject: "hm", Name: "Home-Mandate", Admin: true, Active: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("persons\n%+v\nwant\n%+v", got, want)
	}
	for _, p := range got {
		if err := platform.CheckPerson(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	if want := []string{"users"}; !reflect.DeepEqual(h.calls, want) {
		t.Errorf("calls %q, want %q", h.calls, want)
	}
}

// The household are the persons (person.*) with a user, in the order of the states, with
// their friendly name and the device trackers that are strings of the contract's form.
// Everything else is left to the core: whether the user is active, a system user or
// Home-Mandate's own.
func TestIdentityHouseholdPersons(t *testing.T) {
	h := newIdentityHousehold()
	h.states = append(h.states,
		State{EntityID: "person.markus_2", Attributes: map[string]any{"friendly_name": "Markus (work)", "user_id": "markus",
			"device_trackers": []any{"device_tracker.mac", "with space", "", strings.Repeat("d", platform.MaxIDLength+1)}}},
		State{EntityID: "person.number", Attributes: map[string]any{"user_id": 7, "friendly_name": "Seven"}},
		State{EntityID: "person.empty", Attributes: map[string]any{"user_id": ""}},
		State{EntityID: "person.trackers", Attributes: map[string]any{"user_id": "gast", "device_trackers": "device_tracker.mac"}},
		State{EntityID: "personal.x", Attributes: map[string]any{"user_id": "anna"}},
	)
	h.states[0].Attributes["friendly_name"] = "Markus M."
	var logs bytes.Buffer
	got, err := NewIdentity(h, slog.New(slog.NewTextHandler(&logs, nil))).HouseholdPersons(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []platform.HouseholdPerson{
		{Subject: "markus", Name: "Markus M.", Devices: []string{"device_tracker.iphone_markus", "device_tracker.mac"}},
		{Subject: "anna", Devices: []string{"device_tracker.pixel"}},
		{Subject: "gast"},
		{Subject: "hm", Devices: []string{"device_tracker.pixel", "device_tracker.gone"}},
		{Subject: "markus", Name: "Markus (work)", Devices: []string{"device_tracker.mac"}},
		{Subject: "gast"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("household\n%+v\nwant\n%+v", got, want)
	}
	for _, p := range got {
		if err := platform.CheckHouseholdPerson(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	// One read of the states, nothing else.
	if want := []string{"states"}; !reflect.DeepEqual(h.calls, want) {
		t.Errorf("calls %q, want %q", h.calls, want)
	}
	// One warning with the counts of what was left out (three of person.markus_2, the 7 of
	// person.hm), never the values themselves.
	out := logs.String()
	if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "invalid=4 over_limit=0") ||
		strings.Contains(out, "with space") || strings.Contains(out, strings.Repeat("d", platform.MaxIDLength+1)) {
		t.Errorf("logs = %q", out)
	}
}

// A household without anything left out logs nothing.
func TestIdentityHouseholdLogsNothingWhenComplete(t *testing.T) {
	h := newIdentityHousehold()
	h.states[3].Attributes["device_trackers"] = []any{"device_tracker.pixel"}
	var logs bytes.Buffer
	if _, err := NewIdentity(h, slog.New(slog.NewTextHandler(&logs, nil))).HouseholdPersons(context.Background()); err != nil || logs.Len() != 0 {
		t.Errorf("err %v, logs %q", err, logs.String())
	}
}

// A person with more device trackers than the contract takes keeps the first ones.
func TestIdentityHouseholdKeepsTheMostDevices(t *testing.T) {
	h := newIdentityHousehold()
	trackers := make([]any, platform.MaxPersonDevices+3)
	for i := range trackers {
		trackers[i] = "device_tracker.t" + strings.Repeat("x", i)
	}
	h.states = []State{{EntityID: "person.many", Attributes: map[string]any{"user_id": "markus", "device_trackers": trackers}}}
	var logs bytes.Buffer
	got, err := NewIdentity(h, slog.New(slog.NewTextHandler(&logs, nil))).HouseholdPersons(context.Background())
	if err != nil || len(got) != 1 || len(got[0].Devices) != platform.MaxPersonDevices || platform.CheckHouseholdPerson(got[0]) != nil {
		t.Fatalf("household = %+v, %v", got, err)
	}
	if out := logs.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "invalid=0 over_limit=3") {
		t.Errorf("logs = %q", out)
	}
}

func TestIdentityFails(t *testing.T) {
	for _, call := range []string{"users", "states"} {
		h := newIdentityHousehold()
		h.err = map[string]error{call: ErrDisconnected}
		id := NewIdentity(h, nil)
		var err error
		if call == "users" {
			var got []platform.Person
			got, err = id.Persons(context.Background())
			if got != nil {
				t.Errorf("persons despite the failure: %+v", got)
			}
		} else {
			var got []platform.HouseholdPerson
			got, err = id.HouseholdPersons(context.Background())
			if got != nil {
				t.Errorf("household despite the failure: %+v", got)
			}
		}
		if !errors.Is(err, ErrDisconnected) {
			t.Errorf("%s fails: %v", call, err)
		}
	}
}

// Over the WebSocket API: config/auth/list and get_states, from the allowlist.
func TestClientIdentity(t *testing.T) {
	f := newFakeHA(t)
	f.handle("config/auth/list", func(fakeMsg) (any, *CommandError) {
		return []map[string]any{{"id": "u1", "name": "Markus", "is_owner": true, "is_active": true}}, nil
	})
	f.handle("get_states", func(fakeMsg) (any, *CommandError) {
		return []map[string]any{{"entity_id": "person.markus", "state": "home",
			"attributes": map[string]any{"user_id": "u1", "friendly_name": "Markus M.", "device_trackers": []any{"device_tracker.p"}}}}, nil
	})
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	persons, err := c.Identity().Persons(context.Background())
	if err != nil || !reflect.DeepEqual(persons, []platform.Person{{Subject: "u1", Name: "Markus", Admin: true, Active: true}}) {
		t.Errorf("persons = %+v, %v", persons, err)
	}
	household, err := c.Identity().HouseholdPersons(context.Background())
	if err != nil || !reflect.DeepEqual(household, []platform.HouseholdPerson{{Subject: "u1", Name: "Markus M.", Devices: []string{"device_tracker.p"}}}) {
		t.Errorf("household = %+v, %v", household, err)
	}
}

// FuzzIdentity feeds the adapter's people path with what Home Assistant could answer to
// config/auth/list and get_states: it never panics, reports every user once with the one
// administrator rule, and every household person has a subject and devices of the
// contract's form.
func FuzzIdentity(f *testing.F) {
	f.Add([]byte(`[{"id":"u1","name":"Markus","is_owner":true,"is_active":true,"group_ids":["system-admin"]},{"id":"u2","is_active":false,"is_owner":true}]`),
		[]byte(`[{"entity_id":"person.m","state":"home","attributes":{"user_id":"u1","friendly_name":"M","device_trackers":["device_tracker.a",7,"x y"]}}]`))
	f.Add([]byte(`[{"id":"","system_generated":true}]`), []byte(`[{"entity_id":"person.x","attributes":{"user_id":null,"device_trackers":{}}}]`))
	f.Add([]byte(`[]`), []byte(`[{"entity_id":"person.y","attributes":{"user_id":"a b","friendly_name":"\u00ff"}}]`))
	f.Fuzz(func(t *testing.T, usersData, statesData []byte) {
		var users []AuthUser
		var states []State
		if json.Unmarshal(usersData, &users) != nil || json.Unmarshal(statesData, &states) != nil {
			return
		}
		h := &identityHousehold{phoneHousehold: &phoneHousehold{states: states}, users: users}
		persons, err := NewIdentity(h, nil).Persons(context.Background())
		if err != nil || len(persons) != len(users) {
			t.Fatalf("persons %d of %d users, %v", len(persons), len(users), err)
		}
		for i, p := range persons {
			if p.Subject != users[i].ID || p.Admin != users[i].IsAdmin() || p.Admin && !p.Active || p.System != users[i].SystemGenerated {
				t.Fatalf("person %+v of %+v", p, users[i])
			}
		}
		household, err := NewIdentity(h, nil).HouseholdPersons(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range household {
			if p.Subject == "" || len(p.Devices) > platform.MaxPersonDevices {
				t.Fatalf("household person %+v", p)
			}
			for _, d := range p.Devices {
				if platform.CheckHouseholdPerson(platform.HouseholdPerson{Subject: "s", Devices: []string{d}}) != nil {
					t.Fatalf("device %q of %+v", d, p)
				}
			}
		}
	})
}

func TestIngressRequestUser(t *testing.T) {
	const user = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"one user", []string{user}, user},
		{"the longest ID", []string{strings.Repeat("a", platform.MaxSubjectLength)}, strings.Repeat("a", platform.MaxSubjectLength)},
		{"none", nil, ""},
		{"two", []string{user, user}, ""},
		{"empty", []string{""}, ""},
		{"too long", []string{strings.Repeat("a", platform.MaxSubjectLength+1)}, ""},
		{"with a space", []string{"an na"}, ""},
		{"with a comma", []string{user + "," + user}, ""},
	} {
		r := httptest.NewRequest("GET", "/api/session", nil)
		for _, v := range tc.values {
			r.Header.Add("X-Remote-User-Id", v)
		}
		got, ok := Ingress{}.RequestUser(r)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: RequestUser = %q, %v", tc.name, got, ok)
		}
	}
	// Other headers of Home Assistant name nobody.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Remote-User-Name", "markus")
	r.Header.Set("X-Hass-User-Id", user)
	if got, ok := (Ingress{}).RequestUser(r); ok || got != "" {
		t.Errorf("other headers: %q, %v", got, ok)
	}
}

// FuzzIngressUser: whatever the headers hold, a user is named only by exactly one
// X-Remote-User-Id of the contract's form, and then is that value.
func FuzzIngressUser(f *testing.F) {
	f.Add("8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c", "", false)
	f.Add("a b", "c", true)
	f.Add("local-admin", "local-admin", true)
	f.Fuzz(func(t *testing.T, first, second string, two bool) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header["X-Remote-User-Id"] = []string{first}
		if two {
			r.Header["X-Remote-User-Id"] = append(r.Header["X-Remote-User-Id"], second)
		}
		got, ok := Ingress{}.RequestUser(r)
		want := !two && platform.ValidSubject(first)
		if ok != want || ok && got != first || !ok && got != "" {
			t.Fatalf("RequestUser(%q, %q, %v) = %q, %v", first, second, two, got, ok)
		}
	})
}
