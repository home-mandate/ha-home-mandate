// SPDX-License-Identifier: AGPL-3.0-or-later

package people_test

import (
	"context"
	"errors"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/people"
)

// A person is found by the subject they sign in with. Home Assistant's keep theirs as ID,
// so they need no lookup; the ID of any other person is never taken for a subject.
func TestSignInSubject(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	legacy := newStore(t, db, people.LegacySource)
	if got, err := legacy.SignInSubject(ctx, anna); err != nil || got != anna {
		t.Errorf("legacy subject = %q, %v", got, err)
	}
	house := newStore(t, db, "house")
	id, err := house.EnsureSignIn(ctx, anna, people.SightingSignIn)
	if err != nil || id == anna {
		t.Fatalf("person = %q, %v", id, err)
	}
	if got, err := house.SignInSubject(ctx, id); err != nil || got != anna {
		t.Errorf("subject of %s = %q, %v", id, got, err)
	}
	for _, other := range []string{anna, "", people.CommandLine, "hm-person-00000000000000000000000000000000"} {
		if got, err := house.SignInSubject(ctx, other); !errors.Is(err, people.ErrUnknownPerson) || got != "" {
			t.Errorf("subject of %q = %q, %v", other, got, err)
		}
	}
}

// An approver of the legacy source becomes a person by being added; of any other source
// they must be one already, as their ID is no subject.
func TestEnsureApproverTx(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		source, id string
		want       error
	}{
		{people.LegacySource, ben, nil},
		{"house", ben, people.ErrUnknownPerson},
		{"house", people.CommandLine, people.ErrUnknownPerson},
	} {
		s := newStore(t, db, tc.source)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnsureApproverTx(ctx, tx, tc.id); !errors.Is(err, tc.want) {
			t.Errorf("%s %s: %v, want %v", tc.source, tc.id, err, tc.want)
		}
		_ = tx.Rollback()
	}
	s := newStore(t, db, "house")
	id, err := s.EnsureSignIn(ctx, anna, people.SightingHousehold)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := s.EnsureApproverTx(ctx, tx, id); err != nil {
		t.Errorf("a person of the source: %v", err)
	}
}

// Whose login a subject is, e.g. that of Home-Mandate's own account: a person holds each of
// theirs, nobody else does, and asking makes nobody a person. With Home Assistant the ID is
// the subject, so that no failure of the store can hide the own account.
func TestHoldsSignIn(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	legacy := newStore(t, db, people.LegacySource)
	house := newStore(t, db, "house")
	id, err := house.EnsureSignIn(ctx, anna, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES (?, 'house', 'second', 't', 'sign_in')`, id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		s           *people.Store
		id, subject string
		want        bool
	}{
		{"the ID of Home Assistant", legacy, anna, anna, true},
		{"someone else of Home Assistant", legacy, ben, anna, false},
		{"no account known yet", legacy, "", "", false},
		{"their login", house, id, anna, true},
		{"their second login", house, id, "second", true},
		{"the login of nobody", house, id, "home-mandate", false},
		{"someone else", house, people.IDPrefix + "0", anna, false},
		{"a subject as ID", house, anna, anna, false},
		{"no account of the source known yet", house, id, "", false},
	} {
		if got, err := tc.s.HoldsSignIn(ctx, tc.id, tc.subject); err != nil || got != tc.want {
			t.Errorf("%s: %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
	var persons int
	if err := db.QueryRow(`SELECT count(*) FROM persons`).Scan(&persons); err != nil || persons != 1 {
		t.Errorf("%d persons (%v), want the one signed in", persons, err)
	}
	_ = db.Close()
	if got, err := newStore(t, db, "house").HoldsSignIn(ctx, id, anna); err == nil || got {
		t.Errorf("without the database: %v, %v, want an error", got, err)
	}
	if got, err := legacy.HoldsSignIn(ctx, anna, anna); err != nil || !got {
		t.Errorf("Home Assistant's without the database: %v, %v", got, err)
	}
}

// How the audit log names who has no right: the person if the login has one, else the
// account in a form no ID of a person has, so that a source cannot pass its account off as
// a person of the gateway or as the command line.
func TestActorID(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	s := newStore(t, db, "house")
	id, err := s.EnsureSignIn(ctx, anna, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, source, subject, want string }{
		{"Home Assistant's user", people.LegacySource, "u-plain", "u-plain"},
		{"a person", "house", anna, id},
		{"an account of no person", "house", "plain", "account:plain"},
		{"a person's ID as subject", "house", id, "account:" + id},
		{"a person's ID as subject of Home Assistant", people.LegacySource, id, "account:" + id},
		{"the command line", people.LegacySource, people.CommandLine, "account:" + people.CommandLine},
		{"the same subject elsewhere", "other", anna, "account:" + anna},
	} {
		got, err := s.ActorID(ctx, people.Login{Source: tc.source, Subject: tc.subject})
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
	_ = db.Close()
	if got, err := newStore(t, db, "house").ActorID(ctx, people.Login{Source: "house", Subject: anna}); err == nil || got != "account:"+anna {
		t.Errorf("without the database: %q, %v", got, err)
	}
}
