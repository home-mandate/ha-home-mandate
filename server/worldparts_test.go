// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"net/http"
	"sync"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// swap is a part of the adapter that a test replaces while the gateway runs. It counts the
// calls of each method since then: a hostile part nobody called proves nothing.
type swap[T any] struct {
	mu    sync.Mutex
	part  T
	calls map[string]int
}

func (s *swap[T]) set(part T) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.part, s.calls = part, map[string]int{}
}

// at returns the part for a call of method.
func (s *swap[T]) at(method string) T {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[method]++
	return s.part
}

// uncalled returns those of methods the core did not call since the part is there.
func (s *swap[T]) uncalled(methods ...string) (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range methods {
		if s.calls[m] == 0 {
			out = append(out, m)
		}
	}
	return out
}

// worldParts are the parts of the adapter: the ledger sees each command, message and hint
// before the part of the moment does, and what the part answered of people and commands.
type worldParts struct {
	ledger   *ledger
	executor swap[platform.Executor]
	notifier swap[platform.Notifier]
	board    swap[platform.Board]
	channels swap[platform.ChannelDirectory]
	identity swap[platform.Identity]
	signIn   swap[platform.SignIn]
	frontend swap[platform.Frontend]

	mu   sync.Mutex
	user string // whom the frontend named last, "" for nobody
}

type (
	swappedExecutor struct{ *worldParts }
	swappedNotifier struct{ *worldParts }
	swappedBoard    struct{ *worldParts }
	swappedChannels struct{ *worldParts }
	swappedIdentity struct{ *worldParts }
	swappedSignIn   struct{ *worldParts }
	swappedFrontend struct{ *worldParts }
)

func (p swappedExecutor) Execute(ctx context.Context, c platform.Command) platform.Result {
	ended := p.ledger.executes(ctx, c)
	r := p.executor.at("Execute").Execute(ctx, c)
	ended(r)
	return r
}

func (p swappedNotifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	delivered := p.ledger.sends(ch, m)
	err := p.notifier.at("Send").Send(ctx, ch, m)
	if err == nil && ctx.Err() == nil {
		delivered()
	}
	return err
}

func (p swappedNotifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return p.notifier.at("Clear").Clear(ctx, ch, key)
}

func (p swappedBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	p.ledger.rings(m)
	return p.board.at("Ring").Ring(ctx, key, m)
}
func (p swappedBoard) Clear(ctx context.Context, key string) error {
	return p.board.at("Clear").Clear(ctx, key)
}
func (p swappedBoard) Leftovers(ctx context.Context) ([]string, error) {
	return p.board.at("Leftovers").Leftovers(ctx)
}

func (p swappedChannels) Channels(ctx context.Context, h []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return p.channels.at("Channels").Channels(ctx, h)
}
func (p swappedChannels) CheckChannel(ch platform.Channel) error {
	return p.channels.at("CheckChannel").CheckChannel(ch)
}
func (p swappedChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	return p.channels.at("Resolve").Resolve(ctx, chs)
}

func (p swappedIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	answered := p.ledger.asksForPeople()
	list, err := p.identity.at("Persons").Persons(ctx)
	answered(list, err)
	return list, err
}
func (p swappedIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	return p.identity.at("HouseholdPersons").HouseholdPersons(ctx)
}

func (p swappedSignIn) SignInURL(state string) string {
	return p.signIn.at("SignInURL").SignInURL(state)
}
func (p swappedSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	return p.signIn.at("Complete").Complete(ctx, code)
}

func (p swappedFrontend) RequestUser(r *http.Request) (string, bool) {
	p.names("")
	user, ok := p.frontend.at("RequestUser").RequestUser(r)
	if ok {
		p.names(user)
	}
	return user, ok
}

func (p *worldParts) names(user string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.user = user
}

// named is whom the frontend named for the last request.
func (p *worldParts) named() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.user
}

// behave makes every part keep the contract.
func (p *worldParts) behave() {
	p.executor.set(fake.NewExecutor())
	p.notifier.set(&fake.Notifier{Adapter: wire})
	p.board.set(&fake.Board{})
	p.channels.set(worldChannels())
	p.identity.set(worldIdentity())
	p.signIn.set(&fake.SignIn{People: map[string]platform.Person{"ada's code": {Subject: ada, Name: "Ada"}}})
	p.frontend.set(fake.Frontend{})
}

func (p *worldParts) offers() platform.Parts {
	return platform.Parts{Executor: swappedExecutor{p}, Notifier: swappedNotifier{p}, Board: swappedBoard{p}, Channels: swappedChannels{p},
		Identity: swappedIdentity{p}, Frontend: swappedFrontend{p}, SignIn: func(string) (platform.SignIn, error) { return swappedSignIn{p}, nil }}
}

func worldChannels() fake.Channels {
	return fake.Channels{Devices: []platform.ChannelCandidate{{Channel: olgasPhone, Name: "Olga", Owner: olga}, {Channel: adasPhone, Name: "Ada", Owner: ada},
		{Channel: paulsPhone, Name: "Paul", Owner: paul}}}
}

func worldIdentity() *fake.Identity {
	return fake.NewIdentity([]platform.Person{{Subject: olga, Name: "Olga", Admin: true, Active: true}, {Subject: ada, Name: "Ada", Admin: true, Active: true},
		{Subject: paul, Name: "Paul", Active: true}, {Subject: ownID, Name: "Home-Mandate", Admin: true, Active: true}},
		[]platform.HouseholdPerson{{Subject: olga, Name: "Olga", Devices: []string{olgasPhone.Binding}}, {Subject: ada, Name: "Ada", Devices: []string{adasPhone.Binding}},
			{Subject: paul, Name: "Paul", Devices: []string{paulsPhone.Binding}}})
}
