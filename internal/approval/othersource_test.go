// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// houseSource is a sign-in source whose persons have IDs of the gateway's own.
const houseSource = "house"

// houseEnv are two approvers of houseSource, each with a phone and the UI.
type houseEnv struct {
	svc       *Service
	approvers *Approvers
	persons   *people.Store
	push      *fake.Notifier
	logs      *safeBuffer
	lea, kim  string // their persons; they sign in as "lea" and "kim"
}

func newHouseEnv(t *testing.T) *houseEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: houseSource})
	if err != nil {
		t.Fatal(err)
	}
	e := &houseEnv{persons: persons, push: &fake.Notifier{Adapter: houseSource}, logs: &safeBuffer{}}
	e.approvers = NewApprovers(st.DB(), audit.New(st.DB(), "household:hm-0123456789ab"),
		map[string]ChannelCheck{houseSource: func(platform.Channel) error { return nil }}, persons)
	e.lea, e.kim = e.person(t, "lea"), e.person(t, "kim")
	for subject, id := range map[string]string{"lea": e.lea, "kim": e.kim} {
		ap := Approver{UserID: id, UI: true, Devices: []Device{{Channel: platform.Channel{Adapter: houseSource, Kind: platform.ChannelPush, Address: subject}}}}
		if err := e.approvers.Put(ctx, ap, changer); err != nil {
			t.Fatal(err)
		}
	}
	e.svc = New(Config{Approvers: e.approvers, Notifier: e.push, Language: func() i18n.Lang { return i18n.EN }, MaxTimeout: time.Minute,
		IsAdmin: admins(e.lea, e.kim), Logger: slog.New(slog.NewTextHandler(e.logs, nil))})
	t.Cleanup(func() { e.svc.CancelAll() })
	return e
}

func (e *houseEnv) person(t *testing.T, subject string) string {
	t.Helper()
	id, err := e.persons.EnsureSignIn(context.Background(), subject, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// start asks lea and kim and returns the request with the message delivered first.
func (e *houseEnv) start(t *testing.T) (Pending, fake.Delivery) {
	t.Helper()
	before := len(e.push.Sent())
	p, err := e.svc.Start(context.Background(), e.request())
	if err != nil {
		t.Fatal(err)
	}
	return p, e.push.Sent()[before]
}

func (e *houseEnv) request() Request {
	req := request()
	req.Approvers = []string{e.lea, e.kim}
	return req
}

// unclear are approvers of whom it cannot be told whose account they have.
type unclear struct{ *Approvers }

func (unclear) HoldsLogin(context.Context, string, string) (bool, error) {
	return false, errors.New("database closed")
}

// Home-Mandate's own account of another source is a person with an ID of the gateway's
// own: they are not asked, and their answer does not count, also when the account became
// theirs after the request went out or is a second login of theirs.
func TestTheOwnAccountOfAnotherSource(t *testing.T) {
	e := newHouseEnv(t)
	ctx := context.Background()
	own := ""
	e.svc.cfg.ServiceUser = func() string { return own }
	p, _ := e.start(t)
	if _, err := e.approvers.db.Exec(`INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES (?, ?, 'second', 't', 'sign_in')`,
		e.lea, houseSource); err != nil {
		t.Fatal(err)
	}
	for _, own = range []string{"lea", "second"} {
		if _, err := e.svc.Answer(ctx, p.ID, e.lea, true); !errors.Is(err, ErrNotApprover) {
			t.Errorf("answer of the own account %q = %v", own, err)
		}
		before := len(e.push.Sent())
		next, err := e.svc.Start(ctx, e.request())
		if err != nil {
			t.Fatal(err)
		}
		if sent := e.push.Sent()[before:]; len(sent) != 1 || sent[0].Channel.Address != "kim" {
			t.Errorf("own account %q: asked %+v, want kim alone", own, sent)
		}
		if _, err := e.svc.Answer(ctx, next.ID, e.kim, false); err != nil {
			t.Errorf("answer of someone else = %v", err)
		}
		got, err := e.approvers.ReachOf(ctx, Expected{People: []string{e.lea, e.kim}}, own, admins(e.lea, e.kim))
		if err != nil || !got.People[0].Service || got.People[0].Normal != ReachNone || got.People[1].Service || got.People[1].Normal != ReachPush {
			t.Errorf("own account %q: reach = %+v, %v", own, got.People, err)
		}
	}
	if _, err := e.svc.Answer(ctx, p.ID, e.kim, true); err != nil {
		t.Errorf("the request did not stay open for the others: %v", err)
	}
}

// An approver whose account became Home-Mandate's own after the request went out does not
// answer by push either, whether they approve or deny.
func TestTheOwnAccountDoesNotAnswerByPush(t *testing.T) {
	for _, i := range []int{0, 1} {
		e := newHouseEnv(t)
		own := ""
		e.svc.cfg.ServiceUser = func() string { return own }
		p, sent := e.start(t)
		own = sent.Channel.Address
		e.svc.Answered(platform.Answer{Adapter: houseSource, Choice: sent.Message.Choices[i].ID, User: own})
		if res := <-p.Done; res.Outcome != OutcomeInvalidResponse || res.By != e.person(t, own) {
			t.Errorf("%s by the own account = %+v, want invalid_response by their person", sent.Message.Choices[i].ID[:5], res)
		}
	}
}

// Someone of whom it cannot be told whether they are the own account is not asked, does
// not answer and is not shown as reachable; the log says why.
func TestAnUnclearOwnAccountFailsClosed(t *testing.T) {
	e := newHouseEnv(t)
	ctx := context.Background()
	e.svc.cfg.ServiceUser = func() string { return "home-mandate" }
	p, _ := e.start(t)
	e.svc.cfg.Approvers = unclear{e.approvers}
	if _, err := e.svc.Answer(ctx, p.ID, e.lea, true); !errors.Is(err, ErrNotApprover) {
		t.Errorf("Answer = %v, want ErrNotApprover", err)
	}
	if _, err := e.svc.Start(ctx, e.request()); !errors.Is(err, ErrNoApprover) {
		t.Errorf("Start = %v, want ErrNoApprover", err)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "not known whether") || !strings.Contains(logs, "user_id="+e.lea) {
		t.Errorf("not logged:\n%s", logs)
	}

	closed, err := store.Open(ctx, filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if e.approvers.persons, err = people.NewStore(closed.DB(), people.StoreConfig{SignInSource: houseSource}); err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	got, err := e.approvers.ReachOf(ctx, Expected{People: []string{e.lea}, Normal: [][]string{{e.lea}}}, "home-mandate", admins(e.lea))
	if err != nil || got.People[0].Normal != ReachUnknown || got.People[0].Critical != ReachUnknown || got.Normal != CoverageUnknown {
		t.Errorf("reach = %+v, %v", got, err)
	}
	e.approvers.persons = nil
	if own, err := e.approvers.HoldsLogin(ctx, e.lea, "home-mandate"); own || !errors.Is(err, ErrNoPersons) {
		t.Errorf("without persons: %v, %v", own, err)
	}
	if _, err := e.approvers.ActorID(ctx, houseSource, "lea"); !errors.Is(err, ErrNoPersons) {
		t.Errorf("name without persons: %v", err)
	}
}

// Whoever may not answer is named by their person if they have one, else as an account: one
// whose subject has the form of a person's ID is not taken for that person. The approvers
// are told the same name.
func TestWhoAnsweredWithoutTheRight(t *testing.T) {
	e := newHouseEnv(t)
	plain := e.person(t, "plain")
	for _, tc := range []struct{ name, adapter, subject, want string }{
		{"a person", houseSource, "plain", plain},
		{"an account of no person", houseSource, "nobody", "account:nobody"},
		{"an approver's ID as subject", houseSource, e.kim, "account:" + e.kim},
		{"an approver's subject of another adapter", "other", "lea", "account:lea"},
		{"no user", houseSource, "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, message := e.start(t)
			before := len(e.push.Sent())
			e.svc.Answered(platform.Answer{Adapter: tc.adapter, User: tc.subject, Choice: message.Message.Choices[0].ID})
			if res := result(t, p); res.Outcome != OutcomeInvalidResponse || res.By != tc.want || res.Via != ViaPush {
				t.Errorf("result = %+v, want by %s", res, tc.want)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
			defer cancel()
			sent, err := e.push.WaitSent(ctx, before+2)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(sent[before].Message.Body, tc.want) {
				t.Errorf("warning %q does not name %s", sent[before].Message.Body, tc.want)
			}
		})
	}
}

// slowNames tells who someone is only after release.
type slowNames struct {
	*Approvers
	asked, release chan struct{}
}

func (s slowNames) ActorID(context.Context, string, string) (string, error) {
	close(s.asked)
	<-s.release
	return "account:slow", errors.New("database closed")
}

// An answer comes on the read loop of an adapter: who gave one without the right is looked
// up beside it, and neither the loop nor another request waits for the database, also when
// the request's time runs out meanwhile.
func TestNamingWhoAnsweredBlocksNothing(t *testing.T) {
	e := newHouseEnv(t)
	names := slowNames{e.approvers, make(chan struct{}), make(chan struct{})}
	req := e.request()
	req.Timeout = 50 * time.Millisecond
	p, err := e.svc.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	message := e.push.Sent()[0]
	e.svc.mu.Lock()
	e.svc.cfg.Approvers = names
	e.svc.mu.Unlock()
	answered := make(chan struct{})
	go func() {
		e.svc.Answered(platform.Answer{Adapter: houseSource, User: "nobody", Choice: message.Message.Choices[0].ID})
		close(answered)
	}()
	for name, done := range map[string]chan struct{}{"the answer": answered, "the name": names.asked} {
		select {
		case <-done:
		case <-time.After(testwait.Long):
			t.Fatalf("waiting for %s", name)
		}
	}
	time.Sleep(time.Until(p.Expires) + testwait.Never)
	open := make(chan bool, 1)
	go func() { open <- e.svc.IsOpen(p.ID) }()
	select {
	case is := <-open:
		if is {
			t.Error("the answered request is open")
		}
	case <-time.After(testwait.Long):
		t.Fatal("the service waits for the name")
	}
	close(names.release)
	if res := result(t, p); res.Outcome != OutcomeInvalidResponse || res.By != "account:slow" {
		t.Errorf("result = %+v", res)
	}
	if !slices.Contains(strings.Fields(e.logs.String()), "user_id=nobody") {
		t.Errorf("not logged:\n%s", e.logs.String())
	}
}
