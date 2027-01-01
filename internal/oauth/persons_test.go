// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
)

// Gateway step 6b: an administrator who signs in for an admission becomes a person with
// a login of the sign-in source before the admission runs; one who is no administrator
// does not.
func TestSignInMakesTheAdministratorAPerson(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	b := h.browser()
	_, challenge := pkce()
	if page := b.consentAs(challenge, "admin-code"); page.status != http.StatusOK {
		t.Fatalf("consent = %d", page.status)
	}
	if ok, err := h.persons.IsPerson(ctx, adminUser.Subject); err != nil || !ok {
		t.Errorf("the administrator is no person after signing in: %v, %v", ok, err)
	}
	plain := h.browser()
	back := plain.signIn(plain.get(authorizeQuery(challenge, nil)), "plain-code")
	if back.status != http.StatusForbidden {
		t.Fatalf("sign-in of no administrator = %d", back.status)
	}
	if ok, err := h.persons.IsPerson(ctx, "u-plain"); err != nil || ok {
		t.Errorf("a refused user became a person: %v, %v", ok, err)
	}
}

// Without the persons, or if they cannot be stored, nobody signs in: an internal error
// (500), logged with the user ID.
func TestSignInWithoutPersons(t *testing.T) {
	for _, tc := range []struct {
		name    string
		persons func(t *testing.T) Persons
	}{
		{"no persons", func(*testing.T) Persons { return nil }},
		{"persons that cannot be stored", failingPersons},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			var logs bytes.Buffer
			h.server.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			h.server.cfg.Persons = tc.persons(t)
			b := h.browser()
			_, challenge := pkce()
			if back := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); back.status != http.StatusInternalServerError {
				t.Errorf("sign-in = %d", back.status)
			}
			if !strings.Contains(logs.String(), "user_id="+adminUser.Subject) {
				t.Errorf("logs:\n%s", logs.String())
			}
		})
	}
}

// failingPersons is a persons store whose database is closed.
func failingPersons(t *testing.T) Persons {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "persons.db"))
	if err != nil {
		t.Fatal(err)
	}
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: people.LegacySource})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	return persons
}

// An administrator of another source than Home Assistant's admits agents as their person,
// whose ID the gateway made, and is still asked for as the platform's account.
func TestAnAdministratorOfAnotherSourceAdmitsAsTheirPerson(t *testing.T) {
	h := newHarness(t)
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "persons.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: "house"})
	if err != nil {
		t.Fatal(err)
	}
	h.server.cfg.Persons = persons
	h.adm.SetPersons(persons.IsPerson)
	b := h.browser()
	verifier, challenge := pkce()
	code := b.approve(b.consentAs(challenge, "admin-code"))
	status, tokens, _ := h.tokenRequest(exchangeForm(code, verifier))
	if status != http.StatusOK {
		t.Fatalf("token = %d %v", status, tokens)
	}
	want, err := persons.EnsureSignIn(context.Background(), adminUser.Subject, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.agents.Authenticate(context.Background(), tokens["access_token"].(string), testResource, "")
	if err != nil || a.CreatedBy != want || !strings.HasPrefix(want, people.IDPrefix) {
		t.Errorf("created by %q, want %q (%v)", a.CreatedBy, want, err)
	}
}

// An account without administrator rights is refused under the ID of its person, also one
// who was a person already; an account of no person is marked as one, so that a subject with
// the form of a person's ID never stands for that person, and becomes none.
func TestARefusedAccountOfAnotherSourceIsNoPerson(t *testing.T) {
	h := newHarness(t)
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "persons.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: "house"})
	if err != nil {
		t.Fatal(err)
	}
	h.server.cfg.Persons = persons
	_, challenge := pkce()
	refuse := func() {
		t.Helper()
		b := h.browser()
		if back := b.signIn(b.get(authorizeQuery(challenge, nil)), "plain-code"); back.status != http.StatusForbidden {
			t.Fatalf("sign-in of no administrator = %d", back.status)
		}
	}
	refuse()
	if log := h.auditLog(); !strings.Contains(log, `"id":"account:u-plain"`) || strings.Contains(log, `"id":"u-plain"`) {
		t.Errorf("audit log:\n%s", log)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM persons`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d persons (%v) after a refusal", n, err)
	}
	id, err := persons.EnsureSignIn(context.Background(), "u-plain", people.SightingHousehold)
	if err != nil {
		t.Fatal(err)
	}
	refuse()
	if log := h.auditLog(); !strings.Contains(log, `"id":"`+id+`"`) {
		t.Errorf("audit log does not name the person %s:\n%s", id, log)
	}
}
