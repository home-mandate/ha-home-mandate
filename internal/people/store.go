// SPDX-License-Identifier: AGPL-3.0-or-later

package people

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The persons of the gateway (gateway step 6b, S6-F3): a person is the gateway's own, a
// login is an account of a source (an adapter's sign-in) that the person signs in or
// answers with. A login belongs to exactly one person and never moves to another; a person
// may have several (later). Persons appear on first sighting: a sign-in, the household
// list for approver candidates, an approver being added.

// LegacySource is the source whose subjects are the IDs of their persons (decision G-E5:
// Home Assistant's people keep their IDs): Home Assistant's adapter, the source of the
// logins migration 0027 made for the approvers before persons were stored.
const LegacySource = "hass"

// IDPrefix starts the ID the gateway makes for a person of any other source: the prefix
// and 32 hexadecimal digits, a subject of the contract (platform.ValidSubject) like every
// approver of a mandate.
const IDPrefix = "hm-person-"

// Sighting says how a login came to its person (person_logins.confirmed).
type Sighting string

// The sightings.
const (
	// SightingMigration: the login of an approver stored before persons were (migration
	// 0027 only; Ensure refuses it).
	SightingMigration Sighting = "migration"
	SightingSignIn    Sighting = "sign_in"   // a sign-in to the UI or for an admission
	SightingHousehold Sighting = "household" // the household list for approver candidates
	SightingApprover  Sighting = "approver"  // an approver being added
)

func (h Sighting) valid() bool {
	return h == SightingSignIn || h == SightingHousehold || h == SightingApprover
}

var (
	// ErrInvalidLogin refuses a login, a sighting or a sign-in source not of the contract's
	// form.
	ErrInvalidLogin = errors.New("people: invalid login")
	// ErrLoginConflict means a login would go to a person that is already someone else's:
	// it is never attached silently.
	ErrLoginConflict = errors.New("people: login belongs to another person")
)

// Login is an account of a source: the adapter's name and the platform's subject.
type Login struct {
	Source  string
	Subject string
}

func (l Login) valid() bool {
	return platform.ValidSubject(l.Source) && platform.ValidSubject(l.Subject)
}

// Logins are persons by their logins, a snapshot (SignInLogins).
type Logins map[Login]string

// Person returns the person of the login of source and subject, false if it is none of
// them.
func (l Logins) Person(source, subject string) (string, bool) {
	id, ok := l[Login{Source: source, Subject: subject}]
	return id, ok
}

// StoreConfig wires a Store.
type StoreConfig struct {
	// SignInSource is the one source the gateway signs people in with (AN-F1), today
	// always Home Assistant's adapter; only its logins answer requests and admit agents.
	SignInSource string
	Now          func() time.Time
}

// Store keeps the persons and their logins in the database. It is safe for concurrent
// use, also next to another store over the same database (the command line next to
// serve): every write is one transaction, and the database refuses a login twice.
type Store struct {
	db  *sql.DB
	cfg StoreConfig

	// known are the logins found or written so far. A login never moves and, as no
	// person is ever removed, never goes away: what is known stays true. Known logins are
	// answered without a query.
	mu    sync.RWMutex
	known map[Login]string
}

// NewStore returns the persons in db.
func NewStore(db *sql.DB, cfg StoreConfig) (*Store, error) {
	if !platform.ValidSubject(cfg.SignInSource) {
		return nil, fmt.Errorf("%w: sign-in source", ErrInvalidLogin)
	}
	if db == nil {
		return nil, errors.New("people: no database")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Store{db: db, cfg: cfg, known: map[Login]string{}}, nil
}

// SignInSource is the gateway's sign-in source.
func (s *Store) SignInSource() string { return s.cfg.SignInSource }

// EnsureSignIn is Ensure with a subject of the sign-in source.
func (s *Store) EnsureSignIn(ctx context.Context, subject string, how Sighting) (string, error) {
	return s.Ensure(ctx, Login{Source: s.cfg.SignInSource, Subject: subject}, how)
}

// Ensure returns the person of login, making the person and the login on its first
// sighting: a person of LegacySource under the subject as ID, any other under a new ID
// with IDPrefix. A login of LegacySource whose subject is the ID of a person without
// that login is ErrLoginConflict, nothing is written.
func (s *Store) Ensure(ctx context.Context, login Login, how Sighting) (string, error) {
	if !login.valid() || !how.valid() {
		return "", ErrInvalidLogin
	}
	s.mu.RLock()
	id, ok := s.known[login]
	s.mu.RUnlock()
	if ok {
		return id, nil
	}
	id, err := s.ensure(ctx, login, how)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.known[login] = id
	s.mu.Unlock()
	return id, nil
}

// ensure finds or writes the person of login in one transaction; the store begins
// transactions immediately, so that two sightings of the same login never both write.
func (s *Store) ensure(ctx context.Context, login Login, how Sighting) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT person_id FROM person_logins WHERE source = ? AND subject = ?`, login.Source, login.Subject).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	if id, err = s.newPerson(ctx, tx, login); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES (?, ?, ?, ?, ?)`,
		id, login.Source, login.Subject, s.now(), string(how)); err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	return id, nil
}

// newPerson writes the person of a login seen first inside tx and returns their ID.
func (s *Store) newPerson(ctx context.Context, tx *sql.Tx, login Login) (string, error) {
	id := login.Subject
	if login.Source != LegacySource {
		id = newID()
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO persons (id, created_at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, s.now())
	if err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		// The ID is someone else's (a generated ID cannot repeat: 128 random bits).
		return "", ErrLoginConflict
	}
	return id, nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return IDPrefix + hex.EncodeToString(b[:])
}

func (s *Store) now() string { return s.cfg.Now().UTC().Format(time.RFC3339Nano) }

// SignInLogins returns the logins of the sign-in source of the persons ids: who may
// answer for them. It is read when a request goes out, so that an answer is matched in
// memory, without a query on an adapter's read loop.
func (s *Store) SignInLogins(ctx context.Context, ids []string) (Logins, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("people: read logins: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT person_id, subject FROM person_logins
		WHERE source = ? AND person_id IN (SELECT value FROM json_each(?))`, s.cfg.SignInSource, string(list))
	if err != nil {
		return nil, fmt.Errorf("people: read logins: %w", err)
	}
	defer rows.Close()
	out := Logins{}
	for rows.Next() {
		var id, subject string
		if err := rows.Scan(&id, &subject); err != nil {
			return nil, fmt.Errorf("people: read logins: %w", err)
		}
		out[Login{Source: s.cfg.SignInSource, Subject: subject}] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("people: read logins: %w", err)
	}
	return out, nil
}

// IsPerson tells whether id is a person with a login of the sign-in source: one who can
// sign in, e.g. the human admitting an agent (not the command line's actor).
func (s *Store) IsPerson(ctx context.Context, id string) (bool, error) {
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_logins WHERE person_id = ? AND source = ?)`,
		id, s.cfg.SignInSource).Scan(&ok); err != nil {
		return false, fmt.Errorf("people: read person: %w", err)
	}
	return ok, nil
}
