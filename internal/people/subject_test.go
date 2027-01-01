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
