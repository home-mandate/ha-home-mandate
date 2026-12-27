// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	markus = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	anna   = "1a2b3c4d5e6f708192a3b4c5d6e7f809"
)

func household() *Identity {
	return NewIdentity(
		[]platform.Person{{Subject: markus, Name: "Markus", Admin: true, Active: true}, {Subject: anna, Name: "Anna", Active: true}},
		[]platform.HouseholdPerson{{Subject: markus, Name: "Markus M.", Devices: []string{"phone"}}, {Subject: anna}})
}

func TestIdentityReportsCopies(t *testing.T) {
	id := household()
	ctx := context.Background()
	persons, err := id.Persons(ctx)
	if err != nil || len(persons) != 2 || !persons[0].Admin || persons[1].Admin {
		t.Fatalf("Persons = %+v, %v", persons, err)
	}
	persons[0].Name = "changed"
	members, err := id.HouseholdPersons(ctx)
	if err != nil || len(members) != 2 || members[0].Devices[0] != "phone" {
		t.Fatalf("HouseholdPersons = %+v, %v", members, err)
	}
	members[0].Devices[0] = "changed"
	again, _ := id.Persons(ctx)
	more, _ := id.HouseholdPersons(ctx)
	if again[0].Name != "Markus" || more[0].Devices[0] != "phone" {
		t.Errorf("the identity's own lists changed: %+v, %+v", again, more)
	}
	if p, h := id.Calls(); p != 2 || h != 2 {
		t.Errorf("calls = %d, %d", p, h)
	}
}

func TestIdentitySwitchesAdministrators(t *testing.T) {
	id := household()
	id.SetAdmin(anna, true)
	id.SetAdmin(markus, false)
	id.SetAdmin("nobody", true) // unknown: nothing changes
	persons, _ := id.Persons(context.Background())
	if persons[0].Admin || !persons[1].Admin || len(persons) != 2 {
		t.Errorf("after the switch: %+v", persons)
	}
	id.SetPersons([]platform.Person{{Subject: "x", Active: true}})
	id.SetHousehold(nil)
	persons, _ = id.Persons(context.Background())
	members, _ := id.HouseholdPersons(context.Background())
	if len(persons) != 1 || persons[0].Subject != "x" || len(members) != 0 {
		t.Errorf("after the change: %+v, %+v", persons, members)
	}
}

func TestIdentityFails(t *testing.T) {
	id := household()
	boom := errors.New("platform unreachable")
	id.Fail(boom)
	if got, err := id.Persons(context.Background()); !errors.Is(err, boom) || got != nil {
		t.Errorf("Persons = %+v, %v", got, err)
	}
	if got, err := id.HouseholdPersons(context.Background()); !errors.Is(err, boom) || got != nil {
		t.Errorf("HouseholdPersons = %+v, %v", got, err)
	}
	id.Fail(nil)
	if _, err := id.Persons(context.Background()); err != nil {
		t.Errorf("after the failure: %v", err)
	}
}

func TestIdentityJSONPassesEverythingThroughAndBack(t *testing.T) {
	id := household()
	j := IdentityJSON(t, id)
	persons, err := j.Persons(context.Background())
	if err != nil || !reflect.DeepEqual(persons, []platform.Person{{Subject: markus, Name: "Markus", Admin: true, Active: true}, {Subject: anna, Name: "Anna", Active: true}}) {
		t.Errorf("Persons = %+v, %v", persons, err)
	}
	members, err := j.HouseholdPersons(context.Background())
	if err != nil || len(members) != 2 || members[0].Name != "Markus M." {
		t.Errorf("HouseholdPersons = %+v, %v", members, err)
	}
	// What does not survive the trip is reported.
	f := &failing{TB: t}
	id.SetPersons([]platform.Person{{Subject: "x", Name: "\xff"}})
	_, _ = IdentityJSON(f, id).Persons(context.Background())
	if len(f.msgs) != 1 {
		t.Errorf("reports = %q", f.msgs)
	}
	// Failures pass through as they are.
	boom := errors.New("down")
	id.Fail(boom)
	if _, err := j.Persons(context.Background()); !errors.Is(err, boom) {
		t.Errorf("Persons = %v", err)
	}
	if _, err := j.HouseholdPersons(context.Background()); !errors.Is(err, boom) {
		t.Errorf("HouseholdPersons = %v", err)
	}
}

func TestSignIn(t *testing.T) {
	s := &SignIn{People: map[string]platform.Person{"good": {Subject: markus, Name: "Markus", Active: true}}}
	if got := s.SignInURL("st&1"); got != "https://platform.invalid/signin?state=st%261" {
		t.Errorf("SignInURL = %s", got)
	}
	p, err := s.Complete(context.Background(), "good")
	if err != nil || p.Subject != markus {
		t.Errorf("Complete = %+v, %v", p, err)
	}
	if _, err := s.Complete(context.Background(), "bad"); !errors.Is(err, ErrSignInRefused) {
		t.Errorf("unknown code: %v", err)
	}
	if got := s.Codes(); !reflect.DeepEqual(got, []string{"good", "bad"}) {
		t.Errorf("codes = %q", got)
	}
}

func TestFrontend(t *testing.T) {
	var f Frontend
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{[]string{markus}, markus},
		{nil, ""},
		{[]string{markus, anna}, ""},
		{[]string{"an na"}, ""},
		{[]string{strings.Repeat("s", platform.MaxSubjectLength+1)}, ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		for _, v := range tc.values {
			r.Header.Add(FrontendHeader, v)
		}
		got, ok := f.RequestUser(r)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("RequestUser(%q) = %q, %v", tc.values, got, ok)
		}
	}
}
