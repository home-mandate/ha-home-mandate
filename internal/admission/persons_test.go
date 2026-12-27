// SPDX-License-Identifier: AGPL-3.0-or-later

package admission_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/people"
)

// The admitting human stands for the approvers placeholder only as a stored person with
// a login of the sign-in source (gateway step 6b): an administrator who signed in through
// Home Assistant is one, the command line's actor is none, and neither is an actor of Home
// Assistant's form that never signed in. Whether they are one is read from the store,
// never asked of the platform.
func TestAdmittingHumanStandsForThePlaceholderOnlyAsAPerson(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	other := "1a2b3c4d5e6f708192a3b4c5d6e7f809"
	e.adm.SetApprovers(func(context.Context) ([]string, error) { return []string{other}, nil })
	stranger := audit.Actor{Kind: audit.ActorUser, ID: "0f0e0d0c0b0a09080706050403020100"}
	for _, tc := range []struct {
		name string
		by   audit.Actor
		want []string
	}{
		{"an administrator who signed in", admin, []string{admin.ID, other}},
		{"the command line", audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}, []string{other}},
		{"an actor of Home Assistant's form who never signed in", stranger, []string{other}},
		{"a system actor named like a person", audit.Actor{Kind: audit.ActorSystem, ID: admin.ID}, []string{other}},
	} {
		got, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", tc.by)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(got.People, tc.want) {
			t.Errorf("%s: people = %v, want %v", tc.name, got.People, tc.want)
		}
	}
	// A person of another source only is no person of the sign-in source.
	id, err := e.persons.Ensure(ctx, people.Login{Source: "openhab", Subject: "anna"}, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", audit.Actor{Kind: audit.ActorUser, ID: id}); err != nil || !slices.Equal(got.People, []string{other}) {
		t.Errorf("a person of another source: %v, %v", got.People, err)
	}
	// Admitted, the mandate names the same.
	req := request()
	req.Template = "hm-voice-cautious"
	a, _, err := e.adm.Admit(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := approversIn(t, documentOf(t, e, a.ClientID)); !slices.Equal(got, []string{admin.ID, other}) {
		t.Errorf("approvers = %v", got)
	}
}

// Without the persons no admitting human stands for the placeholder; if they cannot be
// read, nothing is admitted.
func TestAdmittingHumanWithoutPersons(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.adm.SetPersons(nil)
	if got, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", admin); err != nil || len(got.People) != 0 {
		t.Errorf("without persons: %v, %v", got.People, err)
	}
	e.adm.SetPersons(func(context.Context, string) (bool, error) { return false, errors.New("database down") })
	if _, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", admin); err == nil {
		t.Error("approvers shown although the persons could not be read")
	}
	req := request()
	req.Template = "hm-voice-cautious"
	if _, _, err := e.adm.Admit(ctx, req); err == nil {
		t.Error("admitted although the persons could not be read")
	}
}

// The command line's actor is never a person, not even as a stored one (a row from before
// the actor was reserved, or written by hand): it does not stand for the placeholder.
func TestCommandLineIsNoPersonEvenAsAStoredOne(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.db.ExecContext(ctx, `INSERT INTO persons (id, created_at) VALUES (?, '2026-12-01T00:00:00Z')`, people.CommandLine); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.ExecContext(ctx, `INSERT INTO person_logins (person_id, source, subject, since, confirmed)
		VALUES (?, ?, ?, '2026-12-01T00:00:00Z', 'migration')`, people.CommandLine, people.LegacySource, people.CommandLine); err != nil {
		t.Fatal(err)
	}
	got, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", audit.Actor{Kind: audit.ActorUser, ID: people.CommandLine})
	if err != nil || len(got.People) != 0 {
		t.Errorf("the command line stands for the placeholder: %v, %v", got.People, err)
	}
}

// An admitting human left out of the placeholder because they are no person is logged;
// the command line's actor, which never is one, is not.
func TestAdmittingHumanWhoIsNoPersonIsLogged(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var logs bytes.Buffer
	e.adm.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	stranger := audit.Actor{Kind: audit.ActorUser, ID: "0f0e0d0c0b0a09080706050403020100"}
	for _, by := range []audit.Actor{admin, stranger, {Kind: audit.ActorUser, ID: people.CommandLine}} {
		if _, err := e.adm.ApproversFor(ctx, "hm-voice-cautious", by); err != nil {
			t.Fatal(err)
		}
	}
	out := logs.String()
	if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "user_id="+stranger.ID) {
		t.Errorf("logs:\n%s", out)
	}
}
