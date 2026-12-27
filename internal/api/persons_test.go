// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"testing"
)

// confirmedAs is how the login of Home Assistant's subject came to its person; "" if
// there is none.
func (h *harness) confirmedAs(subject string) string {
	h.t.Helper()
	var how string
	_ = h.st.DB().QueryRow(`SELECT confirmed FROM person_logins WHERE source = 'hass' AND subject = ? AND person_id = ?`, subject, subject).Scan(&how)
	return how
}

// Gateway step 6b: an administrator the sign-in source names for a request (Ingress or
// direct mode) becomes a person on their first request, with the same ID; one who is no
// administrator is refused and becomes none.
func TestSignedInAdministratorBecomesAPerson(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if ok, err := h.persons.IsPerson(ctx, adminID); err != nil || ok {
		t.Fatalf("a person before signing in: %v, %v", ok, err)
	}
	h.ok(http.MethodGet, "/api/agents", nil, nil)
	if ok, err := h.persons.IsPerson(ctx, adminID); err != nil || !ok || h.confirmedAs(adminID) != "sign_in" {
		t.Errorf("after signing in: %v, %v, %q", ok, err, h.confirmedAs(adminID))
	}
	if r := h.do(http.MethodGet, "/api/agents", nil, as(guestID)); r.code != http.StatusForbidden {
		t.Fatalf("guest = %d", r.code)
	}
	if ok, err := h.persons.IsPerson(ctx, guestID); err != nil || ok {
		t.Errorf("a refused user became a person: %v, %v", ok, err)
	}
}

// The people of the household offered as approvers are persons once listed.
func TestHouseholdCandidatesBecomePersons(t *testing.T) {
	h := newHarness(t)
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	if len(list.Candidates.People) == 0 {
		t.Fatal("no candidates")
	}
	for _, p := range list.Candidates.People {
		want := "household"
		if p.UserID == adminID {
			want = "sign_in" // seen first by the request itself
		}
		if got := h.confirmedAs(p.UserID); got != want {
			t.Errorf("%s: confirmed %q, want %q", p.UserID, got, want)
		}
	}
	if got := h.confirmedAs(serviceID); got != "" {
		t.Errorf("Home-Mandate's own user became a person: %q", got)
	}
}

// Without the persons nobody is let in.
func TestWithoutPersonsNobodyIsLetIn(t *testing.T) {
	h := newHarness(t)
	h.persons = nil
	h.build()
	if r := h.do(http.MethodGet, "/api/agents", nil); r.code != http.StatusInternalServerError || r.errCode() != codeInternal {
		t.Errorf("without persons = %d %s", r.code, r.body)
	}
}
