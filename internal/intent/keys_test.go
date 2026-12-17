// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	testClient = "hm-client:voice"
	testKey    = "lights-0001"
	testDigest = "sha256:1"
)

var keyStart = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

func (e *env) key(at time.Time) (Keyed, bool) {
	e.t.Helper()
	k, ok, err := e.store.Key(context.Background(), testClient, testKey, at)
	if err != nil {
		e.t.Fatal(err)
	}
	return k, ok
}

func (e *env) claim(at time.Time) error {
	return e.store.Claim(context.Background(), testClient, testKey, "light.kitchen", testDigest, at)
}

// A key is claimed as running, settled with its outcome and names its call for 24 hours.
func TestAKeyNamesItsCallFor24Hours(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, ok := e.key(keyStart); ok {
		t.Fatal("key found before the claim")
	}
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if k, ok := e.key(keyStart); !ok || k.Status != KeyRunning || k.EntityID != "light.kitchen" || k.ParamsDigest != testDigest || !k.At.Equal(keyStart) {
		t.Errorf("running key = %+v, %v", k, ok)
	}
	if err := e.claim(keyStart.Add(time.Minute)); !errors.Is(err, ErrKeyTaken) {
		t.Errorf("second claim = %v", err)
	}
	ended := keyStart.Add(2 * time.Second)
	if err := e.store.Settle(ctx, testClient, testKey, KeyFailed, "outcome_unknown", ended); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Settle(ctx, testClient, testKey, KeyExecuted, "", ended.Add(time.Second)); !errors.Is(err, ErrKeyNotRunning) {
		t.Errorf("second Settle = %v", err)
	}
	if k, ok := e.key(keyStart.Add(KeyTTL - time.Millisecond)); !ok || k.Status != KeyFailed || k.Error != "outcome_unknown" || !k.At.Equal(ended) {
		t.Errorf("settled key (settled once) = %+v, %v", k, ok)
	}
	if _, ok := e.key(keyStart.Add(KeyTTL)); ok {
		t.Error("key found after 24 hours")
	}
	// Expired, the key may name another call.
	if err := e.claim(keyStart.Add(KeyTTL)); err != nil {
		t.Errorf("claim after 24 hours = %v", err)
	}
	if k, ok := e.key(keyStart.Add(KeyTTL)); !ok || k.Status != KeyRunning || k.Error != "" {
		t.Errorf("claimed again = %+v, %v", k, ok)
	}
}

func TestSettleRefusesRunning(t *testing.T) {
	e := newEnv(t)
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Settle(context.Background(), testClient, testKey, KeyRunning, "", keyStart); !errors.Is(err, ErrStore) {
		t.Errorf("Settle running = %v", err)
	}
}

func TestExpireKeysDeletesKeysOf24Hours(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Claim(ctx, testClient, "lights-0002", "light.kitchen", testDigest, keyStart.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := e.store.ExpireKeys(ctx, keyStart.Add(KeyTTL-time.Millisecond)); err != nil || n != 0 {
		t.Errorf("before 24 hours: %d, %v", n, err)
	}
	if n, err := e.store.ExpireKeys(ctx, keyStart.Add(KeyTTL)); err != nil || n != 1 {
		t.Errorf("after 24 hours: %d, %v", n, err)
	}
	var left int
	if err := e.db.QueryRow(`SELECT count(*) FROM direct_keys WHERE idempotency_key = 'lights-0002'`).Scan(&left); err != nil || left != 1 {
		t.Errorf("younger key: %d, %v", left, err)
	}
}

// A key still running at start was cut off by the end of the process: failed with
// outcome_unknown, also without an intent (ended before the intent was stored).
func TestRecoverSetsRunningKeysToOutcomeUnknown(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Claim(ctx, testClient, "lights-0002", "light.kitchen", testDigest, keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Settle(ctx, testClient, "lights-0002", KeyExecuted, "", keyStart); err != nil {
		t.Fatal(err)
	}
	now := keyStart.Add(time.Minute)
	e.store.SetClock(func() time.Time { return now })
	if n, err := e.store.Recover(ctx, e.log); err != nil || n != 0 {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if k, _ := e.key(now); k.Status != KeyFailed || k.Error != ErrorOutcomeUnknown || !k.At.Equal(now) {
		t.Errorf("running key after Recover = %+v", k)
	}
	k, _, err := e.store.Key(ctx, testClient, "lights-0002", now)
	if err != nil || k.Status != KeyExecuted || !k.At.Equal(keyStart) {
		t.Errorf("settled key after Recover = %+v, %v", k, err)
	}
	if !strings.Contains(e.logs.String(), "keys=1") {
		t.Errorf("log = %s", e.logs.String())
	}
}

func TestKeysFailWithTheStore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.db.Exec(`DROP TABLE direct_keys`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.store.Key(ctx, testClient, testKey, keyStart); !errors.Is(err, ErrStore) {
		t.Errorf("Key = %v", err)
	}
	if err := e.claim(keyStart); !errors.Is(err, ErrStore) {
		t.Errorf("Claim = %v", err)
	}
	if err := e.store.Settle(ctx, testClient, testKey, KeyFailed, "", keyStart); !errors.Is(err, ErrStore) {
		t.Errorf("Settle = %v", err)
	}
	if _, err := e.store.ExpireKeys(ctx, keyStart); !errors.Is(err, ErrStore) {
		t.Errorf("ExpireKeys = %v", err)
	}
	if _, err := e.store.Recover(ctx, e.log); !errors.Is(err, ErrStore) {
		t.Errorf("Recover = %v", err)
	}
}

// A settle that finds no running key (removed with its agent, expired, or settled
// already) says so: the outcome was not stored.
func TestSettleWithoutARunningKeySaysSo(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.store.Settle(ctx, testClient, testKey, KeyExecuted, "", keyStart); !errors.Is(err, ErrKeyNotRunning) {
		t.Errorf("Settle without a key = %v", err)
	}
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Settle(ctx, testClient, testKey, KeyExecuted, "", keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Settle(ctx, testClient, testKey, KeyFailed, "", keyStart); !errors.Is(err, ErrKeyNotRunning) {
		t.Errorf("second Settle = %v", err)
	}
}

// A released key names nothing: the call it was claimed for sent nothing, and the same
// key may be claimed again. A settled key is not released.
func TestAReleasedKeyNamesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.claim(keyStart); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Release(ctx, testClient, testKey); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.key(keyStart); ok {
		t.Error("key found after the release")
	}
	if err := e.claim(keyStart.Add(time.Second)); err != nil {
		t.Errorf("claim after the release = %v", err)
	}
	if err := e.store.Settle(ctx, testClient, testKey, KeyExecuted, "", keyStart.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Release(ctx, testClient, testKey); err != nil {
		t.Fatal(err)
	}
	if k, ok := e.key(keyStart.Add(time.Minute)); !ok || k.Status != KeyExecuted {
		t.Errorf("settled key after a release = %+v, %v", k, ok)
	}
	if _, err := e.db.Exec(`DROP TABLE direct_keys`); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Release(ctx, testClient, testKey); !errors.Is(err, ErrStore) {
		t.Errorf("Release without the table = %v", err)
	}
}

// A fault of the key table does not keep the intents from being recorded at start: both
// run, and the error is returned.
func TestRecoverRecordsTheIntentsWhenTheKeysFail(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.store.Begin(ctx, entry()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`DROP TABLE direct_keys`); err != nil {
		t.Fatal(err)
	}
	n, err := e.store.Recover(ctx, e.log)
	if !errors.Is(err, ErrStore) {
		t.Errorf("Recover = %v, want ErrStore", err)
	}
	if n != 1 || e.count() != 0 || len(e.entries()) != 1 {
		t.Errorf("recorded %d, intents left %d, entries %d", n, e.count(), len(e.entries()))
	}
}

// A claim whose rows cannot be counted failed in the store; it is no key taken.
func TestAClaimThatCannotCountItsRowsIsAStoreError(t *testing.T) {
	s := New(sql.OpenDB(uncountedConnector{}), nil)
	if err := s.Claim(context.Background(), testClient, testKey, "light.kitchen", testDigest, keyStart); !errors.Is(err, ErrStore) || errors.Is(err, ErrKeyTaken) {
		t.Errorf("Claim = %v, want ErrStore", err)
	}
}

// uncountedConnector is a database whose statements run but cannot tell how many rows
// they changed.
type uncountedConnector struct{}

func (c uncountedConnector) Connect(context.Context) (driver.Conn, error) { return uncountedConn{}, nil }
func (c uncountedConnector) Driver() driver.Driver                        { return nil }

type uncountedConn struct{}

func (uncountedConn) Prepare(string) (driver.Stmt, error) { return uncountedStmt{}, nil }
func (uncountedConn) Close() error                        { return nil }
func (uncountedConn) Begin() (driver.Tx, error)           { return nil, errors.New("no transactions") }

type uncountedStmt struct{}

func (uncountedStmt) Close() error                               { return nil }
func (uncountedStmt) NumInput() int                              { return -1 }
func (uncountedStmt) Exec([]driver.Value) (driver.Result, error) { return uncountedResult{}, nil }
func (uncountedStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, errors.New("no rows") }

type uncountedResult struct{}

func (uncountedResult) LastInsertId() (int64, error) { return 0, errors.New("no id") }
func (uncountedResult) RowsAffected() (int64, error) { return 0, errors.New("rows not counted") }
