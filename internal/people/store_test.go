// SPDX-License-Identifier: AGPL-3.0-or-later

package people_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	anna = "0123456789abcdef0123456789abcdef"
	ben  = "fedcba9876543210fedcba9876543210"
)

var storeStart = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.DB()
}

func newStore(t *testing.T, db *sql.DB, source string) *people.Store {
	t.Helper()
	s, err := people.NewStore(db, people.StoreConfig{SignInSource: source, Now: func() time.Time { return storeStart }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type loginRow struct{ person, source, subject, since, confirmed string }

func logins(t *testing.T, db *sql.DB) []loginRow {
	t.Helper()
	rows, err := db.Query(`SELECT person_id, source, subject, since, confirmed FROM person_logins ORDER BY source, subject`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []loginRow
	for rows.Next() {
		var r loginRow
		if err := rows.Scan(&r.person, &r.source, &r.subject, &r.since, &r.confirmed); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func countPersons(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM persons`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The source of the logins migration 0027 made is Home Assistant's adapter.
func TestLegacySourceIsHomeAssistants(t *testing.T) {
	if people.LegacySource != "hass" {
		t.Errorf("LegacySource = %q", people.LegacySource)
	}
}

// A person of Home Assistant's source keeps the subject as ID (G-E5); Ensure is
// idempotent and writes the person and the login once, with how it was seen.
func TestEnsureHomeAssistantPerson(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	id, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn)
	if err != nil || id != anna {
		t.Fatalf("Ensure = %q, %v; want %q", id, err, anna)
	}
	for _, how := range []people.Sighting{people.SightingSignIn, people.SightingHousehold, people.SightingApprover} {
		again, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, how)
		if err != nil || again != anna {
			t.Fatalf("Ensure again (%s) = %q, %v", how, again, err)
		}
	}
	// A second store over the same database (the command line next to serve) finds it.
	again, err := newStore(t, db, people.LegacySource).Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingApprover)
	if err != nil || again != anna {
		t.Fatalf("Ensure of another store = %q, %v", again, err)
	}
	want := []loginRow{{anna, people.LegacySource, anna, storeStart.Format(time.RFC3339Nano), "sign_in"}}
	if got := logins(t, db); len(got) != 1 || got[0] != want[0] {
		t.Errorf("logins %+v, want %+v", got, want)
	}
	if n := countPersons(t, db); n != 1 {
		t.Errorf("%d persons, want 1", n)
	}
	var created string
	if err := db.QueryRow(`SELECT created_at FROM persons WHERE id = ?`, anna).Scan(&created); err != nil || created != storeStart.Format(time.RFC3339Nano) {
		t.Errorf("created_at %q, %v", created, err)
	}
	if s.SignInSource() != people.LegacySource {
		t.Errorf("SignInSource = %q", s.SignInSource())
	}
}

// A login of any other source gets a person under an ID the gateway makes, with its
// prefix; the same login always finds that person, another login gets another one.
func TestEnsureOtherSourceGetsGeneratedID(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	id, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: anna}, people.SightingSignIn)
	if err != nil || id == anna || !strings.HasPrefix(id, people.IDPrefix) || !platform.ValidSubject(id) ||
		len(id) != len(people.IDPrefix)+32 {
		t.Fatalf("Ensure = %q, %v", id, err)
	}
	again, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: anna}, people.SightingHousehold)
	if err != nil || again != id {
		t.Fatalf("Ensure again = %q, %v; want %q", again, err, id)
	}
	other, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: ben}, people.SightingSignIn)
	if err != nil || other == id || !strings.HasPrefix(other, people.IDPrefix) {
		t.Fatalf("Ensure of another login = %q, %v", other, err)
	}
	// The same subject of Home Assistant is another person.
	hass, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn)
	if err != nil || hass != anna {
		t.Fatalf("Ensure of Home Assistant's anna = %q, %v", hass, err)
	}
	if n := countPersons(t, db); n != 3 {
		t.Errorf("%d persons, want 3", n)
	}
}

// A login never moves to another person: a subject of Home Assistant that is the ID of
// a person of another source is refused, and nothing is written.
func TestLoginNeverMoves(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	id, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: "anna"}, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: id}, people.SightingSignIn); !errors.Is(err, people.ErrLoginConflict) || got != "" {
		t.Errorf("Ensure of a subject that names another person = %q, %v", got, err)
	}
	// A person without a login of the subject (only a damaged store has one).
	if _, err := db.Exec(`INSERT INTO persons (id, created_at) VALUES (?, 't')`, ben); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: ben}, people.SightingSignIn); !errors.Is(err, people.ErrLoginConflict) || got != "" {
		t.Errorf("Ensure of a person's ID without their login = %q, %v", got, err)
	}
	if got := logins(t, db); len(got) != 1 || got[0].person != id || got[0].source != "openhab" {
		t.Errorf("logins %+v", got)
	}
	if n := countPersons(t, db); n != 2 {
		t.Errorf("%d persons, want 2", n)
	}
}

// Ensure takes only logins and sightings of the contract's form.
func TestEnsureRefusesInvalidLogins(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		login people.Login
		how   people.Sighting
	}{
		{"no subject", people.Login{Source: people.LegacySource}, people.SightingSignIn},
		{"a subject with a space", people.Login{Source: people.LegacySource, Subject: "an na"}, people.SightingSignIn},
		{"a long subject", people.Login{Source: people.LegacySource, Subject: strings.Repeat("a", platform.MaxSubjectLength+1)}, people.SightingSignIn},
		{"no source", people.Login{Subject: anna}, people.SightingSignIn},
		{"a source with a line break", people.Login{Source: "hass\nlevel=ERROR", Subject: anna}, people.SightingSignIn},
		{"no sighting", people.Login{Source: people.LegacySource, Subject: anna}, ""},
		{"the migration's sighting", people.Login{Source: people.LegacySource, Subject: anna}, people.SightingMigration},
		{"an unknown sighting", people.Login{Source: people.LegacySource, Subject: anna}, "guess"},
	} {
		if id, err := s.Ensure(ctx, tc.login, tc.how); !errors.Is(err, people.ErrInvalidLogin) || id != "" {
			t.Errorf("%s: Ensure = %q, %v", tc.name, id, err)
		}
	}
	if n := countPersons(t, db); n != 0 {
		t.Errorf("%d persons after invalid logins", n)
	}
}

// The longest subject still makes a person of Home Assistant's source.
func TestEnsureLongestSubject(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	long := strings.Repeat("a", platform.MaxSubjectLength)
	if id, err := s.Ensure(context.Background(), people.Login{Source: people.LegacySource, Subject: long}, people.SightingSignIn); err != nil || id != long {
		t.Errorf("Ensure = %q, %v", id, err)
	}
}

// Concurrent sightings of the same login make one person.
func TestEnsureConcurrently(t *testing.T) {
	db := openDB(t)
	stores := []*people.Store{newStore(t, db, people.LegacySource), newStore(t, db, people.LegacySource)}
	ctx := context.Background()
	const n = 16
	ids := make([]string, 2*n)
	errs := make([]error, 2*n)
	var wg sync.WaitGroup
	for i := range 2 * n {
		wg.Go(func() {
			login := people.Login{Source: people.LegacySource, Subject: anna}
			if i%2 == 1 {
				login = people.Login{Source: "openhab", Subject: anna}
			}
			ids[i], errs[i] = stores[i%len(stores)].Ensure(ctx, login, people.SightingSignIn)
		})
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[i%2] {
			t.Errorf("Ensure %d = %q, %v; want %q", i, ids[i], errs[i], ids[i%2])
		}
	}
	if ids[0] != anna || ids[1] == anna {
		t.Errorf("ids %q %q", ids[0], ids[1])
	}
	if got := logins(t, db); len(got) != 2 {
		t.Errorf("logins %+v", got)
	}
	if c := countPersons(t, db); c != 2 {
		t.Errorf("%d persons, want 2", c)
	}
}

// EnsureSignIn is Ensure with the gateway's sign-in source.
func TestEnsureSignIn(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, "openhab")
	id, err := s.EnsureSignIn(context.Background(), anna, people.SightingSignIn)
	if err != nil || !strings.HasPrefix(id, people.IDPrefix) {
		t.Fatalf("EnsureSignIn = %q, %v", id, err)
	}
	if got := logins(t, db); len(got) != 1 || got[0].source != "openhab" || got[0].subject != anna || got[0].person != id {
		t.Errorf("logins %+v", got)
	}
}

// The store needs a sign-in source of the contract's form.
func TestNewStoreNeedsASignInSource(t *testing.T) {
	db := openDB(t)
	for _, source := range []string{"", "ha ss", "knx.tp", strings.Repeat("s", platform.MaxSubjectLength+1)} {
		if s, err := people.NewStore(db, people.StoreConfig{SignInSource: source}); !errors.Is(err, people.ErrInvalidLogin) || s != nil {
			t.Errorf("NewStore(%q) = %v, %v", source, s, err)
		}
	}
	if _, err := people.NewStore(nil, people.StoreConfig{SignInSource: people.LegacySource}); err == nil {
		t.Error("NewStore without a database")
	}
	// Without a clock the store takes the time of day.
	s, err := people.NewStore(db, people.StoreConfig{SignInSource: people.LegacySource})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	if _, err := s.EnsureSignIn(context.Background(), anna, people.SightingSignIn); err != nil {
		t.Fatal(err)
	}
	var created string
	if err := db.QueryRow(`SELECT created_at FROM persons`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if at, err := time.Parse(time.RFC3339Nano, created); err != nil || at.Before(before.Add(-time.Second)) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("created_at %q, %v", created, err)
	}
}

// SignInLogins are the logins of the sign-in source of the persons asked for, by login;
// logins of other sources and of other persons are not among them.
func TestSignInLogins(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	for _, l := range []people.Login{{Source: people.LegacySource, Subject: anna}, {Source: people.LegacySource, Subject: ben}} {
		if _, err := s.Ensure(ctx, l, people.SightingSignIn); err != nil {
			t.Fatal(err)
		}
	}
	other, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: anna}, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	// A second login of anna of another source.
	if _, err := db.Exec(`INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES (?, 'matrix', 'anna', 't', 'sign_in')`, anna); err != nil {
		t.Fatal(err)
	}
	got, err := s.SignInLogins(ctx, []string{anna, other, "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("logins %+v, want only anna's of hass", got)
	}
	if id, ok := got.Person(people.LegacySource, anna); !ok || id != anna {
		t.Errorf("Person(hass, anna) = %q, %v", id, ok)
	}
	for _, l := range []people.Login{{Source: people.LegacySource, Subject: ben}, {Source: "openhab", Subject: anna}, {Source: "matrix", Subject: "anna"},
		{Source: "", Subject: anna}, {Source: people.LegacySource, Subject: ""}} {
		if id, ok := got.Person(l.Source, l.Subject); ok || id != "" {
			t.Errorf("Person(%q, %q) = %q, %v", l.Source, l.Subject, id, ok)
		}
	}
	if none, err := s.SignInLogins(ctx, nil); err != nil || len(none) != 0 {
		t.Errorf("SignInLogins(nil) = %+v, %v", none, err)
	}
	if !got.Has(anna) || got.Has(ben) || got.Has(other) {
		t.Errorf("Has: %+v", got)
	}
	var empty people.Logins
	if empty.Has(anna) {
		t.Error("no logins has anna")
	}
	if id, ok := empty.Person(people.LegacySource, anna); ok || id != "" {
		t.Errorf("Person of no logins = %q, %v", id, ok)
	}
	// Only the sign-in source counts: a store of another source sees only its logins.
	byOther, err := newStore(t, db, "openhab").SignInLogins(ctx, []string{anna, other})
	if err != nil || len(byOther) != 1 {
		t.Fatalf("SignInLogins of openhab = %+v, %v", byOther, err)
	}
	if id, ok := byOther.Person("openhab", anna); !ok || id != other {
		t.Errorf("Person(openhab, anna) = %q, %v", id, ok)
	}
}

// IsPerson tells whether an ID is a person with a login of the sign-in source.
func TestIsPerson(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	if _, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn); err != nil {
		t.Fatal(err)
	}
	other, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: ben}, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{{anna, true}, {other, false}, {ben, false}, {"local-admin", false}, {"", false}} {
		if got, err := s.IsPerson(ctx, tc.id); err != nil || got != tc.want {
			t.Errorf("IsPerson(%q) = %v, %v; want %v", tc.id, got, err, tc.want)
		}
	}
}

// A store whose database is gone fails, and caches nothing it did not write.
func TestStoreErrors(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	if _, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	// Known from memory: no query.
	if id, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn); err != nil || id != anna {
		t.Errorf("Ensure of a known login = %q, %v", id, err)
	}
	if id, err := s.Ensure(ctx, people.Login{Source: people.LegacySource, Subject: ben}, people.SightingSignIn); err == nil || id != "" {
		t.Errorf("Ensure without a database = %q, %v", id, err)
	}
	if id, err := s.Ensure(ctx, people.Login{Source: "openhab", Subject: ben}, people.SightingSignIn); err == nil || id != "" {
		t.Errorf("Ensure of another source without a database = %q, %v", id, err)
	}
	if l, err := s.SignInLogins(ctx, []string{anna}); err == nil || l != nil {
		t.Errorf("SignInLogins without a database = %+v, %v", l, err)
	}
	if ok, err := s.IsPerson(ctx, anna); err == nil || ok {
		t.Errorf("IsPerson without a database = %v, %v", ok, err)
	}
}

// The command line's actor is never a person: it cannot be seen as a login of any
// source, and a person under its ID (a row of an older store, or made by hand) is no
// person either (review of step 6b).
func TestCommandLineIsNoPerson(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	if people.CommandLine != "local-admin" {
		t.Errorf("CommandLine = %q", people.CommandLine)
	}
	for _, source := range []string{people.LegacySource, "openhab"} {
		if id, err := s.Ensure(ctx, people.Login{Source: source, Subject: people.CommandLine}, people.SightingApprover); !errors.Is(err, people.ErrInvalidLogin) || id != "" {
			t.Errorf("Ensure of the command line (%s) = %q, %v", source, id, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO persons (id, created_at) VALUES ('local-admin', 't')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES ('local-admin', 'hass', 'local-admin', 't', 'migration')`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.IsPerson(ctx, people.CommandLine); err != nil || ok {
		t.Errorf("IsPerson(local-admin) = %v, %v", ok, err)
	}
}

// A login already stored is found while another connection holds the write lock: only a
// login seen first waits for it (review of step 6b).
func TestEnsureOfAKnownLoginWhileTheDatabaseIsWriteLocked(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	if _, err := newStore(t, db, people.LegacySource).Ensure(ctx, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn); err != nil {
		t.Fatal(err)
	}
	lock, err := db.BeginTx(ctx, nil) // immediate: holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(ctx, `INSERT INTO persons (id, created_at) VALUES ('locker', 't')`); err != nil {
		t.Fatal(err)
	}
	fresh := newStore(t, db, people.LegacySource) // nothing in memory, as after a restart
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if id, err := fresh.Ensure(short, people.Login{Source: people.LegacySource, Subject: anna}, people.SightingSignIn); err != nil || id != anna {
		t.Errorf("Ensure of a stored login under a write lock = %q, %v", id, err)
	}
}

// EnsureTx writes the person within the caller's transaction: rolled back, nothing is
// stored and nothing is remembered; committed and remembered, it is known.
func TestEnsureTx(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db, people.LegacySource)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := s.EnsureSignInTx(ctx, tx, anna, people.SightingApprover) // never remembered
	if err != nil || id != anna {
		t.Fatalf("EnsureSignInTx = %q, %v", id, err)
	}
	_ = tx.Rollback()
	if n := countPersons(t, db); n != 0 {
		t.Errorf("%d persons after a rollback", n)
	}
	if ok, err := s.IsPerson(ctx, anna); err != nil || ok {
		t.Errorf("IsPerson after a rollback = %v, %v", ok, err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, remember, err := s.EnsureSignInTx(ctx, tx, anna, people.SightingApprover)
	if err != nil || id != anna {
		t.Fatalf("EnsureSignInTx = %q, %v", id, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	remember()
	_ = db.Close()
	// From memory now, without the database.
	if id, err := s.EnsureSignIn(ctx, anna, people.SightingSignIn); err != nil || id != anna {
		t.Errorf("EnsureSignIn after commit = %q, %v", id, err)
	}
	if _, _, err := s.EnsureSignInTx(ctx, nil, people.CommandLine, people.SightingApprover); !errors.Is(err, people.ErrInvalidLogin) {
		t.Errorf("EnsureSignInTx of the command line = %v", err)
	}
}
