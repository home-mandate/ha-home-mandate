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
	"strings"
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

// CommandLine is the ID of the actor of the administration commands (audit.Actor
// local-admin). It is never a person: no login has it as subject, and a person stored
// under it (a row of an older store, or made by hand) is no person for IsPerson, so that
// the command line never stands for an admitting human.
const CommandLine = "local-admin"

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
	// ErrUnknownPerson means an ID is no person with a login of the sign-in source.
	ErrUnknownPerson = errors.New("people: unknown person")
)

// Login is an account of a source: the adapter's name and the platform's subject.
type Login struct {
	Source  string
	Subject string
}

func (l Login) valid() bool {
	return platform.ValidAdapterName(l.Source) && platform.ValidSubject(l.Subject) && l.Subject != CommandLine
}

// Logins are persons by their logins, a snapshot (SignInLogins).
type Logins map[Login]string

// Person returns the person of the login of source and subject, false if it is none of
// them.
func (l Logins) Person(source, subject string) (string, bool) {
	id, ok := l[Login{Source: source, Subject: subject}]
	return id, ok
}

// Has tells whether person has a login among l.
func (l Logins) Has(person string) bool {
	for _, id := range l {
		if id == person {
			return true
		}
	}
	return false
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
	if !platform.ValidAdapterName(cfg.SignInSource) {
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
// that login is ErrLoginConflict, nothing is written. A login already stored is read
// without a write lock: only one seen first waits for it.
func (s *Store) Ensure(ctx context.Context, login Login, how Sighting) (string, error) {
	if !login.valid() || !how.valid() {
		return "", ErrInvalidLogin
	}
	id, err := s.personOf(ctx, login)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	tx, err := s.db.BeginTx(ctx, nil) // immediate: two sightings of a login never both write
	if err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if id, err = s.ensureIn(ctx, tx, login, how); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	s.remember(login, id)
	return id, nil
}

// EnsureSignInTx is Ensure of a subject of the sign-in source within the caller's
// transaction tx, e.g. of an approver being added together with the approver. Once tx is
// committed, the caller calls remember; after a rollback it does not.
func (s *Store) EnsureSignInTx(ctx context.Context, tx *sql.Tx, subject string, how Sighting) (id string, remember func(), err error) {
	login := Login{Source: s.cfg.SignInSource, Subject: subject}
	if !login.valid() || !how.valid() {
		return "", nil, ErrInvalidLogin
	}
	if id, ok := s.remembered(login); ok {
		return id, func() {}, nil
	}
	if id, err = s.ensureIn(ctx, tx, login, how); err != nil {
		return "", nil, err
	}
	return id, func() { s.remember(login, id) }, nil
}

// EnsureApproverTx makes sure id is a person who can be an approver, within the caller's
// transaction tx, as EnsureSignInTx. With LegacySource an approver's ID is their subject,
// so that adding one is a sighting; the login of another person is ErrLoginConflict. Of
// any other source only a person who was seen before has an ID: else ErrUnknownPerson.
func (s *Store) EnsureApproverTx(ctx context.Context, tx *sql.Tx, id string) (remember func(), err error) {
	if s.cfg.SignInSource != LegacySource {
		_, err := s.subjectOf(ctx, tx, id)
		return func() {}, err
	}
	got, remember, err := s.EnsureSignInTx(ctx, tx, id, SightingApprover)
	if err != nil {
		return nil, err
	}
	if got != id {
		return nil, fmt.Errorf("%w: the person of the sign-in has another ID", ErrLoginConflict)
	}
	return remember, nil
}

// SignInSubject returns the subject the person id signs in with: what the platform calls
// them, e.g. to ask it for their name or their rights. It is ErrUnknownPerson if id is no
// person with a login of the sign-in source. The IDs of LegacySource are its subjects.
func (s *Store) SignInSubject(ctx context.Context, id string) (string, error) {
	if s.cfg.SignInSource == LegacySource {
		return id, nil
	}
	return s.subjectOf(ctx, s.db, id)
}

// HoldsSignIn tells whether the person id holds the login of subject, an account of the
// sign-in source: whether they are Home-Mandate's own account, which never approves. It
// makes nobody a person; an error means it cannot be told, which callers take as yes. An
// empty subject, an account not known yet, is nobody's. The IDs of LegacySource are its
// subjects, compared without the database.
func (s *Store) HoldsSignIn(ctx context.Context, id, subject string) (bool, error) {
	if subject == "" {
		return false, nil
	}
	if s.cfg.SignInSource == LegacySource {
		return id == subject, nil
	}
	holder, err := s.personOf(ctx, Login{Source: s.cfg.SignInSource, Subject: subject})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && holder == id, err
}

// accountPrefix starts the name of an account without a person (ActorID): with its colon no
// subject and so no ID of a person (platform.ValidSubject).
const accountPrefix = "account:"

// ActorID names in the audit log whoever login belongs to, without making them a person:
// someone refused stays none. It is the ID of their person; for an account of no person, or
// if that cannot be read (with the error), its subject marked as an account. An account of
// LegacySource is named by its subject, the ID its person has or would have.
func (s *Store) ActorID(ctx context.Context, login Login) (string, error) {
	if login.Source == LegacySource && login.valid() && !strings.HasPrefix(login.Subject, IDPrefix) {
		return login.Subject, nil
	}
	id, err := s.personOf(ctx, login)
	if errors.Is(err, sql.ErrNoRows) {
		return accountPrefix + login.Subject, nil
	}
	if err != nil {
		return accountPrefix + login.Subject, err
	}
	return id, nil
}

// SignInActorID is ActorID of a subject of the sign-in source.
func (s *Store) SignInActorID(ctx context.Context, subject string) (string, error) {
	return s.ActorID(ctx, Login{Source: s.cfg.SignInSource, Subject: subject})
}

// personOf returns the person of a stored login, sql.ErrNoRows if there is none.
func (s *Store) personOf(ctx context.Context, login Login) (string, error) {
	if id, ok := s.remembered(login); ok {
		return id, nil
	}
	id, err := s.find(ctx, s.db, login)
	if err != nil {
		return "", err
	}
	s.remember(login, id)
	return id, nil
}

// subjectOf reads the subject of the person id; their first one, should they have several.
func (s *Store) subjectOf(ctx context.Context, q querier, id string) (string, error) {
	if id == CommandLine {
		return "", ErrUnknownPerson
	}
	var subject string
	err := q.QueryRowContext(ctx, `SELECT subject FROM person_logins WHERE person_id = ? AND source = ? ORDER BY since, subject LIMIT 1`,
		id, s.cfg.SignInSource).Scan(&subject)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrUnknownPerson
	case err != nil:
		return "", fmt.Errorf("people: read person: %w", err)
	}
	return subject, nil
}

func (s *Store) remembered(login Login) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.known[login]
	return id, ok
}

func (s *Store) remember(login Login, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known[login] = id
}

// querier is the database or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// find returns the person of a stored login, sql.ErrNoRows if there is none.
func (s *Store) find(ctx context.Context, q querier, login Login) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT person_id FROM person_logins WHERE source = ? AND subject = ?`, login.Source, login.Subject).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", sql.ErrNoRows
	case err != nil:
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	return id, nil
}

// ensureIn finds or writes the person of login inside tx, reading again under its lock.
func (s *Store) ensureIn(ctx context.Context, tx *sql.Tx, login Login, how Sighting) (string, error) {
	id, err := s.find(ctx, tx, login)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if id, err = s.newPerson(ctx, tx, login); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES (?, ?, ?, ?, ?)`,
		id, login.Source, login.Subject, s.now(), string(how)); err != nil {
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
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("people: ensure person: %w", err)
	}
	if n != 1 {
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
	if id == CommandLine {
		return false, nil
	}
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_logins WHERE person_id = ? AND source = ?)`,
		id, s.cfg.SignInSource).Scan(&ok); err != nil {
		return false, fmt.Errorf("people: read person: %w", err)
	}
	return ok, nil
}
