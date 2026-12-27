// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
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

// An approver whose login belongs to a person of another ID is refused on the field of
// the user ID, not of the devices (review of step 6b).
func TestApproverOfAnotherPersonIsRefusedOnTheUserID(t *testing.T) {
	h := newHarness(t)
	db := h.st.DB()
	if _, err := db.Exec(`INSERT INTO persons (id, created_at) VALUES ('hm-person-0123456789abcdef0123456789abcdef', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO person_logins (person_id, source, subject, since, confirmed)
		VALUES ('hm-person-0123456789abcdef0123456789abcdef', 'hass', ?, '2026-12-01T00:00:00Z', 'sign_in')`, annaID); err != nil {
		t.Fatal(err)
	}
	r := h.do(http.MethodPut, "/api/approvers/"+annaID, putBody(nil, true, false, nil))
	if r.errCode() != codeInvalidInput || r.field() != "/user_id" {
		t.Errorf("code %d, error %q, field %q", r.code, r.errCode(), r.field())
	}
}

// separatePersons gives h a persons store of its own database, returned to be closed: a
// store that fails while the rest of the gateway works.
func separatePersons(t *testing.T, h *harness) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "persons.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if h.persons, err = people.NewStore(st.DB(), people.StoreConfig{SignInSource: hass.AdapterName}); err != nil {
		t.Fatal(err)
	}
	h.build()
	return st
}

// If the signed-in administrator cannot be stored as a person, the request is refused as
// an internal error, and the log names the user.
func TestFailingPersonsRefuseTheSignedInAdministrator(t *testing.T) {
	h := newHarness(t)
	_ = separatePersons(t, h).Close()
	if r := h.do(http.MethodGet, "/api/agents", nil); r.code != http.StatusInternalServerError || r.errCode() != codeInternal {
		t.Errorf("request = %d %s", r.code, r.body)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "user_id="+adminID) {
		t.Errorf("logs:\n%s", logs)
	}
}

// If the people of the household cannot be stored as persons, they are not offered as
// approvers: the list fails as an internal error.
func TestFailingPersonsOfferNoCandidates(t *testing.T) {
	h := newHarness(t)
	st := separatePersons(t, h)
	h.ok(http.MethodGet, "/api/agents", nil, nil) // the administrator is a person now
	_ = st.Close()
	if r := h.do(http.MethodGet, "/api/approvers", nil); r.code != http.StatusInternalServerError || r.errCode() != codeInternal {
		t.Errorf("approvers = %d %s", r.code, r.body)
	}
}
