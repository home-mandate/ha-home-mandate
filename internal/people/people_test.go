// SPDX-License-Identifier: AGPL-3.0-or-later

package people

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

const (
	markus  = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	anna    = "1a2b3c4d5e6f708192a3b4c5d6e7f809"
	gast    = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	former  = "00000000000000000000000000000001"
	service = "fedcba9876543210fedcba9876543210"
	system  = "supervisor00000000000000000000000"
)

var start = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func persons() []platform.Person {
	return []platform.Person{
		{Subject: markus, Name: "Markus", Admin: true, Active: true},
		{Subject: anna, Name: "Anna", Admin: true, Active: true},
		{Subject: gast, Name: "Gast", Active: true},
		{Subject: former, Name: "Former"},
		{Subject: service, Name: "Home-Mandate", Admin: true, Active: true},
		{Subject: system, Name: "Supervisor", Admin: true, Active: true, System: true},
	}
}

func household() []platform.HouseholdPerson {
	return []platform.HouseholdPerson{
		{Subject: markus, Name: "Markus M.", Devices: []string{"phone"}},
		{Subject: gast, Name: "Gast"},
		{Subject: anna},
		{Subject: service, Name: "HM"},
		{Subject: system, Name: "Supervisor"},
		{Subject: former, Name: "Former"},
		{Subject: "nobody0000000000000000000000000", Name: "No account"},
	}
}

type harness struct {
	id   *fake.Identity
	now  *clock
	logs *bytes.Buffer
	dir  *Directory
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{id: fake.NewIdentity(persons(), household()), now: &clock{t: start}, logs: &bytes.Buffer{}}
	h.dir = New(Config{Identity: fake.IdentityJSON(t, h.id), Service: func() string { return service }, Now: h.now.now,
		Logger: slog.New(slog.NewTextHandler(h.logs, nil))})
	return h
}

func (h *harness) admin(t *testing.T, subject string) bool {
	t.Helper()
	ok, err := h.dir.IsAdmin(context.Background(), subject)
	if err != nil {
		t.Fatalf("IsAdmin(%s) = %v", subject, err)
	}
	return ok
}

func TestIsAdmin(t *testing.T) {
	h := newHarness(t)
	for subject, want := range map[string]bool{markus: true, anna: true, gast: false, former: false, service: true, system: true,
		"unknown": false, "": false} {
		if got := h.admin(t, subject); got != want {
			t.Errorf("IsAdmin(%q) = %v, want %v", subject, got, want)
		}
	}
	if p, _ := h.id.Calls(); p != 1 {
		t.Errorf("Persons asked %d times, want once within the TTL", p)
	}
}

// Administrator rights need an active account, even if an adapter says otherwise.
func TestIsAdminNeedsAnActiveAccount(t *testing.T) {
	h := newHarness(t)
	h.id.SetPersons([]platform.Person{{Subject: markus, Admin: true, Active: false}, {Subject: anna, Admin: true, Active: true}})
	if h.admin(t, markus) || !h.admin(t, anna) {
		t.Error("an inactive administrator counted, or an active one did not")
	}
	if !strings.Contains(h.logs.String(), "platform: invalid person: admin") {
		t.Errorf("logs: %s", h.logs)
	}
}

// Rights given or withdrawn take effect within TTL, not before.
func TestRightsTakeEffectWithinTTL(t *testing.T) {
	h := newHarness(t)
	if !h.admin(t, markus) {
		t.Fatal("markus is no administrator")
	}
	h.id.SetAdmin(markus, false)
	h.id.SetAdmin(gast, true)
	h.now.add(TTL - time.Nanosecond)
	if !h.admin(t, markus) || h.admin(t, gast) {
		t.Error("changed before TTL")
	}
	h.now.add(time.Nanosecond)
	if h.admin(t, markus) || !h.admin(t, gast) {
		t.Error("not changed after TTL")
	}
	if p, _ := h.id.Calls(); p != 2 {
		t.Errorf("Persons asked %d times", p)
	}
}

// A clock that goes back asks again rather than trust the list longer.
func TestClockGoingBackRefreshes(t *testing.T) {
	h := newHarness(t)
	h.admin(t, markus)
	h.now.add(-time.Second)
	h.admin(t, markus)
	if p, _ := h.id.Calls(); p != 2 {
		t.Errorf("Persons asked %d times, want 2", p)
	}
}

// Without a current answer nobody is an administrator (fail closed), never from the list
// before; the platform is asked again only after Retry, also when the clock goes back.
func TestFailsClosed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.admin(t, markus)
	h.now.add(TTL)
	boom := errors.New("platform down")
	h.id.Fail(boom)
	ok, err := h.dir.IsAdmin(ctx, markus)
	if ok || !errors.Is(err, ErrUnavailable) || !errors.Is(err, boom) {
		t.Fatalf("IsAdmin during the failure = %v, %v", ok, err)
	}
	h.id.Fail(nil)
	h.now.add(Retry - time.Nanosecond)
	if ok, err := h.dir.IsAdmin(ctx, markus); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("IsAdmin within Retry = %v, %v", ok, err)
	}
	if p, _ := h.id.Calls(); p != 2 {
		t.Errorf("Persons asked %d times within Retry, want 2", p)
	}
	h.now.add(time.Nanosecond)
	if !h.admin(t, markus) {
		t.Error("not answered again after Retry")
	}
	// A failure while the clock goes back is not kept.
	h.now.add(TTL)
	h.id.Fail(boom)
	_, _ = h.dir.IsAdmin(ctx, markus)
	h.id.Fail(nil)
	h.now.add(-time.Second)
	if !h.admin(t, markus) {
		t.Error("failure kept although the clock went back")
	}
}

func TestWithoutIdentityNobodyIsAdmin(t *testing.T) {
	d := New(Config{})
	if ok, err := d.IsAdmin(context.Background(), markus); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("IsAdmin = %v, %v", ok, err)
	}
	if _, err := d.Household(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Household = %v", err)
	}
	if _, ok := d.Name(context.Background(), markus); ok {
		t.Error("name without identity")
	}
}

// deadlineIdentity records the deadline of the calls.
type deadlineIdentity struct {
	platform.Identity
	left time.Duration
}

func (d *deadlineIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	deadline, ok := ctx.Deadline()
	if ok {
		d.left = time.Until(deadline)
	}
	return persons(), nil
}

func TestPersonsAreAskedWithATimeout(t *testing.T) {
	id := &deadlineIdentity{}
	d := New(Config{Identity: id})
	if _, err := d.IsAdmin(context.Background(), markus); err != nil {
		t.Fatal(err)
	}
	if id.left <= 0 || id.left > Timeout {
		t.Errorf("time left = %v, want up to %v", id.left, Timeout)
	}
}

func TestOtherAdmin(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, tc := range []struct {
		persons []platform.Person
		user    string
		want    bool
	}{
		{persons(), markus, true}, // anna
		{persons(), gast, true},
		{[]platform.Person{{Subject: markus, Admin: true, Active: true}}, markus, false},
		// Neither Home-Mandate's own account nor a system account nor an inactive one counts.
		{[]platform.Person{{Subject: markus, Admin: true, Active: true}, {Subject: service, Admin: true, Active: true},
			{Subject: system, Admin: true, Active: true, System: true}, {Subject: former}, {Subject: gast, Active: true}}, markus, false},
		{[]platform.Person{{Subject: anna, Admin: true, Active: true}}, markus, true},
	} {
		h.id.SetPersons(tc.persons)
		h.now.add(TTL)
		got, err := h.dir.OtherAdmin(ctx, tc.user)
		if err != nil || got != tc.want {
			t.Errorf("OtherAdmin(%s) among %+v = %v, %v; want %v", tc.user, tc.persons, got, err, tc.want)
		}
	}
	h.now.add(TTL)
	h.id.Fail(errors.New("down"))
	if ok, err := h.dir.OtherAdmin(ctx, markus); ok || !errors.Is(err, ErrUnavailable) {
		t.Errorf("OtherAdmin during a failure = %v, %v", ok, err)
	}
}

func TestOtherAdminWithoutService(t *testing.T) {
	d := New(Config{Identity: fake.NewIdentity([]platform.Person{{Subject: markus, Admin: true, Active: true},
		{Subject: service, Admin: true, Active: true}}, nil)})
	if ok, err := d.OtherAdmin(context.Background(), markus); err != nil || !ok {
		t.Errorf("OtherAdmin without a known own account = %v, %v", ok, err)
	}
}

func TestName(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.id.SetPersons(append(persons(), platform.Person{Subject: "noname", Active: true}))
	for subject, want := range map[string]string{markus: "Markus", service: "Home-Mandate", "noname": "", "unknown": "", "": ""} {
		got, ok := h.dir.Name(ctx, subject)
		if got != want || ok != (want != "") {
			t.Errorf("Name(%q) = %q, %v; want %q", subject, got, ok, want)
		}
	}
	if p, _ := h.id.Calls(); p != 1 {
		t.Errorf("Persons asked %d times", p) // the empty subject asks nothing
	}
	h.now.add(TTL)
	h.id.Fail(errors.New("down"))
	if got, ok := h.dir.Name(ctx, markus); ok || got != "" {
		t.Errorf("Name during a failure = %q, %v", got, ok)
	}
}

// The household are the people with an active account that is neither a system account
// nor Home-Mandate's own, in the adapter's order, with the account's name where the person
// has none, and the administrators marked.
func TestHousehold(t *testing.T) {
	h := newHarness(t)
	got, err := h.dir.Household(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Member{
		{Subject: markus, Name: "Markus M.", Admin: true, Person: household()[0]},
		{Subject: gast, Name: "Gast", Person: household()[1]},
		{Subject: anna, Name: "Anna", Admin: true, Person: household()[2]},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("household\n%+v\nwant\n%+v", got, want)
	}
	if reported := Reported(got); !reflect.DeepEqual(reported, []platform.HouseholdPerson{household()[0], household()[1], household()[2]}) {
		t.Errorf("reported = %+v", reported)
	}
	if p, hh := h.id.Calls(); p != 1 || hh != 1 {
		t.Errorf("calls = %d, %d", p, hh)
	}
	// Every list reads the household again; the accounts come from the cache.
	if _, err := h.dir.Household(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p, hh := h.id.Calls(); p != 1 || hh != 2 {
		t.Errorf("calls = %d, %d", p, hh)
	}
}

func TestHouseholdIsEmptyNotNil(t *testing.T) {
	d := New(Config{Identity: fake.NewIdentity(persons(), nil)})
	got, err := d.Household(context.Background())
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Household = %#v, %v", got, err)
	}
	if r := Reported(got); r == nil || len(r) != 0 {
		t.Errorf("Reported = %#v", r)
	}
}

// What the adapter reports against the contract is left out and logged, by its field.
func TestInvalidPeopleAreLeftOut(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("n", platform.MaxNameBytes+1)
	h.id.SetPersons(append(persons(), platform.Person{Subject: "an na", Name: "Bad", Admin: true, Active: true},
		platform.Person{Subject: "toolong", Name: long, Admin: true, Active: true}))
	h.id.SetHousehold([]platform.HouseholdPerson{{Subject: markus, Name: long}, {Subject: "an na"}, {Subject: anna, Devices: []string{"a b"}},
		{Subject: gast, Name: "Gast"}})
	got, err := h.dir.Household(context.Background())
	if err != nil || len(got) != 1 || got[0].Subject != gast {
		t.Fatalf("household = %+v, %v", got, err)
	}
	if h.admin(t, "an na") || h.admin(t, "toolong") {
		t.Error("an invalid person counts as administrator")
	}
	logs := h.logs.String()
	for _, field := range []string{"subject", "name", "devices"} {
		if !strings.Contains(logs, "platform: invalid person: "+field) {
			t.Errorf("no log of the field %s: %s", field, logs)
		}
	}
	if strings.Contains(logs, "an na") || strings.Contains(logs, long) {
		t.Errorf("the untrusted values are logged: %s", logs)
	}
}

func TestHouseholdFailsClosed(t *testing.T) {
	boom := errors.New("down")
	// The accounts fail.
	h := newHarness(t)
	h.id.Fail(boom)
	if got, err := h.dir.Household(context.Background()); got != nil || !errors.Is(err, ErrUnavailable) || !errors.Is(err, boom) {
		t.Errorf("Household = %+v, %v", got, err)
	}
	// The household fails after the accounts were read.
	h = newHarness(t)
	h.admin(t, markus)
	h.id.Fail(boom)
	if got, err := h.dir.Household(context.Background()); got != nil || !errors.Is(err, ErrUnavailable) || !errors.Is(err, boom) {
		t.Errorf("Household = %+v, %v", got, err)
	}
}

// The cache is safe for concurrent use and asks the platform once for many at a time.
func TestConcurrentUse(t *testing.T) {
	h := newHarness(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, _ = h.dir.IsAdmin(context.Background(), markus)
			_, _ = h.dir.Household(context.Background())
		})
	}
	wg.Wait()
	if p, _ := h.id.Calls(); p != 1 {
		t.Errorf("Persons asked %d times", p)
	}
}
