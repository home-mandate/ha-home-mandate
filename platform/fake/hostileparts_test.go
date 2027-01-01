// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/textclean"
)

var (
	olgasPhone = platform.Channel{Adapter: "fake", Kind: platform.ChannelPush, Address: "phone_olga", Binding: "dev-olga"}
	paulsPhone = platform.Channel{Adapter: "fake", Kind: platform.ChannelPush, Address: "phone_paul", Binding: "dev-paul"}
)

func twoPhones() Channels {
	return Channels{Devices: []platform.ChannelCandidate{{Channel: olgasPhone, Name: "Olga"}, {Channel: paulsPhone, Name: "Paul"}}}
}

func twoPeople() *Identity {
	return NewIdentity([]platform.Person{{Subject: "olga", Name: "Olga", Admin: true, Active: true}, {Subject: "paul", Name: "Paul", Active: true}},
		[]platform.HouseholdPerson{{Subject: "olga", Devices: []string{"dev-olga"}}, {Subject: "paul", Devices: []string{"dev-paul"}}})
}

func TestHostileTextIsFitForNobody(t *testing.T) {
	if !strings.ContainsFunc(HostileText, textclean.IsHidden) || !strings.ContainsFunc(HostileText, textclean.IsBreak) || len(HostileText) < 10000 {
		t.Error("the text has no hidden character, no line break or an end")
	}
	bad := platform.Resource{ID: "light.hall", Name: HostileName, Category: "light"}
	got, rejected, err := platform.Check(platform.Snapshot{Started: time.Unix(1, 0), Resources: []platform.Resource{bad}}, lightsOnly{})
	if err != nil || len(rejected) > 0 || len(got.Resources) != 1 || !strings.ContainsFunc(HostileName, textclean.IsHidden) {
		t.Errorf("the short name: %+v, %v, %v", got, rejected, err)
	}
}

// lightsOnly is a vocabulary of lights.
type lightsOnly struct{}

func (lightsOnly) Category(c string) bool  { return c == "light" }
func (lightsOnly) Action(_, _ string) bool { return false }

// Every call of every part that fails does so as its name says.
func TestHostilePartsFailAsNamed(t *testing.T) {
	type call = func(ctx context.Context) error
	calls := func(name string, release chan struct{}) map[string]call {
		n, b := HostileNotifiers(&Notifier{}, release)[name], HostileBoards(release)[name]
		c, i := HostileChannels(twoPhones(), paulsPhone, release)[name], HostileIdentities(twoPeople(), release)[name]
		s := HostileSignIns("paul", release)[name]
		return map[string]call{
			"Send":             func(ctx context.Context) error { return n.Send(ctx, olgasPhone, platform.Message{}) },
			"Notifier.Clear":   func(ctx context.Context) error { return n.Clear(ctx, olgasPhone, "hm_1") },
			"Ring":             func(ctx context.Context) error { return b.Ring(ctx, "hm_1", platform.Message{}) },
			"Board.Clear":      func(ctx context.Context) error { return b.Clear(ctx, "hm_1") },
			"Leftovers":        func(ctx context.Context) error { _, err := b.Leftovers(ctx); return err },
			"Channels":         func(ctx context.Context) error { _, err := c.Channels(ctx, nil); return err },
			"Resolve":          func(ctx context.Context) error { _, err := c.Resolve(ctx, nil); return err },
			"Persons":          func(ctx context.Context) error { _, err := i.Persons(ctx); return err },
			"HouseholdPersons": func(ctx context.Context) error { _, err := i.HouseholdPersons(ctx); return err },
			"Complete":         func(ctx context.Context) error { _, err := s.Complete(ctx, "code"); return err },
		}
	}
	for name := range failures(nil) {
		for what := range calls(name, nil) {
			t.Run(name+", "+what, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					release := make(chan struct{})
					ends := endOf(t, calls(name, release)[what], release)
					if want := map[string]string{"panics": "panicked at once", "ends its goroutine": "ended its goroutine at once", "fails": "failed at once",
						"hangs": "failed with its context", "ignores ctx": "answered when released"}[name]; ends != want {
						t.Errorf("%s, want %s", ends, want)
					}
				})
			})
		}
	}
}

// endOf tells how and when call ended, whose context ends after a second; release is closed
// after two.
func endOf(t *testing.T, call func(context.Context) error, release chan struct{}) string {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start, how := time.Now(), make(chan string, 1)
	go func() {
		end := "ended its goroutine"
		defer func() {
			if recover() != nil {
				end = "panicked"
			}
			how <- end
		}()
		if err := call(ctx); err != nil {
			end = "failed"
		} else {
			end = "answered"
		}
	}()
	time.AfterFunc(2*time.Second, func() { close(release) })
	end := <-how
	when := map[time.Duration]string{0: " at once", time.Second: " with its context", 2 * time.Second: " when released"}[time.Since(start)]
	time.Sleep(3 * time.Second) // the timer ends within the bubble
	return end + when
}

func TestHostileNotifiersDeliverAsNamed(t *testing.T) {
	for name, want := range map[string]struct {
		sent  int
		fails bool
	}{"claims to deliver": {0, false}, "delivers twice": {2, false}, "delivers and fails": {1, true}, "changes the message": {1, false}} {
		n := &Notifier{}
		m := platform.Message{Key: "hm_1", Title: "T", Body: "B", Choices: []platform.Choice{{ID: "HM_APPROVE_0", Label: "Yes"}, {ID: "HM_DENY_0", Label: "No"}}}
		hostile := HostileNotifiers(n, nil)[name]
		err := hostile.Send(t.Context(), olgasPhone, m)
		if sent := len(n.Sent()); sent != want.sent || (err != nil) != want.fails {
			t.Errorf("%s: %d messages, error %v", name, sent, err)
		}
		if changed := m.Choices[0].ID == "HM_DENY_0"; changed != (name == "changes the message") {
			t.Errorf("%s: the caller's choices %+v", name, m.Choices)
		}
		if err := hostile.Clear(t.Context(), olgasPhone, "hm_1"); err != nil {
			t.Errorf("%s: Clear: %v", name, err)
		}
	}
}

func TestAHostileBoardHasLeftoversOutsideTheContract(t *testing.T) {
	b := HostileBoards(nil)["leftovers outside the contract"]
	if keys, err := b.Leftovers(t.Context()); err != nil || !slices.Contains(keys, HostileText) || b.Ring(t.Context(), "hm_1", platform.Message{}) == nil {
		t.Errorf("leftovers %d, error %v", len(keys), err)
	}
}

func TestHostileChannelsLieAsNamed(t *testing.T) {
	asked := []platform.Channel{olgasPhone, {Adapter: "fake", Kind: platform.ChannelPush, Address: "phone_gone", Binding: "dev-gone"}}
	right, err := twoPhones().Resolve(t.Context(), asked)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := twoPhones().Channels(t.Context(), nil)
	for name, c := range HostileChannels(twoPhones(), paulsPhone, nil) {
		if _, fails := failures(nil)[name]; fails {
			continue
		}
		if c.CheckChannel(olgasPhone) != nil || (c.CheckChannel(platform.Channel{}) == nil) != (name == "admits every channel") {
			t.Errorf("%s: CheckChannel is not the contract's", name)
		}
		got, err := c.Resolve(t.Context(), asked)
		offered, errList := c.Channels(t.Context(), nil)
		if err != nil || errList != nil {
			t.Errorf("%s: %v, %v", name, err, errList)
		}
		if lies := !reflect.DeepEqual(got, right); lies != strings.HasPrefix(name, "resolves ") {
			t.Errorf("%s: resolved to %.300v", name, got)
		}
		if lies := !reflect.DeepEqual(offered, list); lies != strings.HasPrefix(name, "offers ") {
			t.Errorf("%s: offered %.300v", name, offered)
		}
	}
	if c := HostileChannels(twoPhones(), paulsPhone, nil); c["fails"].CheckChannel(olgasPhone) == nil || !panics(func() { _ = c["panics"].CheckChannel(olgasPhone) }) {
		t.Error("CheckChannel does not fail as named")
	}
	fails := HostileChannels(HostileChannels(twoPhones(), paulsPhone, nil)["fails"], paulsPhone, nil)
	if _, err := fails["resolves to nothing"].Resolve(t.Context(), asked); err == nil {
		t.Error("the failure of the good directory was lost")
	}
}

// panics tells whether call does.
func panics(call func()) (did bool) {
	defer func() { did = recover() != nil }()
	call()
	return false
}

func TestHostileIdentitiesLieAsNamed(t *testing.T) {
	good := twoPeople()
	persons, _ := good.Persons(t.Context())
	household, _ := good.HouseholdPersons(t.Context())
	for name := range HostileIdentities(good, nil) {
		if _, fails := failures(nil)[name]; fails {
			continue
		}
		i := HostileIdentities(good, nil)[name]
		p, err := i.Persons(t.Context())
		h, errH := i.HouseholdPersons(t.Context())
		if err != nil || errH != nil {
			t.Errorf("%s: %v, %v", name, err, errH)
		}
		_, ofPersons := personLies()[name]
		if lies := !reflect.DeepEqual(p, persons); lies != ofPersons {
			t.Errorf("%s: persons %.300v", name, p)
		}
		if lies := !reflect.DeepEqual(h, household); lies == ofPersons {
			t.Errorf("%s: household %.300v", name, h)
		}
	}
	if again, _ := good.Persons(t.Context()); !reflect.DeepEqual(again, persons) {
		t.Errorf("the lies changed the good identity: %.300v", again)
	}
}

func TestHostileSignInsNameSomebodyWhoMayNotEnter(t *testing.T) {
	for name, s := range HostileSignIns("paul", nil) {
		if name == "has no page" || name == "panics for its page" {
			if (name == "has no page") == panics(func() { _ = s.SignInURL("st") }) {
				t.Errorf("%s: not as named", name)
			}
			if _, err := s.Complete(t.Context(), "any"); err == nil {
				t.Errorf("%s: somebody signed in", name)
			}
			continue
		}
		if !strings.HasPrefix(s.SignInURL("st"), (&SignIn{}).SignInURL("st")) {
			t.Errorf("%s: no address to sign in at", name)
		}
		if _, fails := failures(nil)[name]; fails {
			continue
		}
		if p, err := s.Complete(t.Context(), "any"); err != nil || !p.Admin || !p.Active || p.Subject == "olga" {
			t.Errorf("%s: %.300v, %v", name, p, err)
		}
	}
}

func TestHostileFrontendsNameNobodyWhoMayEnter(t *testing.T) {
	for name, f := range HostileFrontends("paul") {
		if name == "panics" {
			if !panics(func() { f.RequestUser(nil) }) {
				t.Error("it does not panic")
			}
			continue
		}
		if subject, ok := f.RequestUser(nil); !ok || subject == "olga" {
			t.Errorf("%s: %.50q, %v", name, subject, ok)
		}
	}
}

// Every script says something else than the good message, and none the same as another.
func TestHostileAnswersAndDismissalsAreNotTheGoodOne(t *testing.T) {
	a := platform.Answer{Adapter: "fake", User: "olga", Choice: "HM_APPROVE_0123"}
	answers := HostileAnswers(a, "paul", "svc")
	seen := map[platform.Answer]string{a: "the good one"}
	for _, name := range slices.Sorted(maps.Keys(answers)) {
		for _, s := range answers[name] {
			if s.Answer == nil || seen[*s.Answer] != "" {
				t.Errorf("%s is %q", name, seen[*s.Answer])
				continue
			}
			seen[*s.Answer] = name
		}
	}
	for name, want := range map[string]string{"without the nonce": "HM_APPROVE_", "with the nonce alone": "0123", "with an unknown nonce": "HM_APPROVE_0000", "cut": "HM_APPROVE_012"} {
		if got := answers[name][0].Answer.Choice; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	d := platform.Dismissal{Adapter: "fake", User: "olga", Key: "hm_1"}
	for name, steps := range HostileDismissals(d) {
		if same := *steps[0].Dismissal == d; same != (len(steps) > 1) {
			t.Errorf("%s: %d steps, the good one: %v", name, len(steps), same)
		}
	}
}
