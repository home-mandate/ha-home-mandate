// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"context"
	"net/http"
	"testing"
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

// Without the persons, or if they cannot be stored, nobody signs in.
func TestSignInWithoutPersons(t *testing.T) {
	h := newHarness(t)
	h.server.cfg.Persons = nil
	b := h.browser()
	_, challenge := pkce()
	if back := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); back.status != http.StatusBadGateway {
		t.Errorf("sign-in without persons = %d", back.status)
	}
}
