// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"sync"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// The platform of this package's tests, where platform/fake has no part of its own: its
// phones, its pages and the command line on it. How the adapter of Home Assistant fills
// these parts is tested in internal/hass, both together in internal/hassconfig.

// adapterName is the adapter of the tests: the name that data stored without one belongs
// to, so that the tests also cover the databases of today.
const adapterName = approval.LegacyAdapter

// uiProxy is the proxy in front of the UI.
var uiProxy = netip.MustParseAddr("172.30.32.2")

// panelOf returns the pages of the app slug in the platform's own interface; none without
// a slug.
func panelOf(slug string) func(path string) string {
	return func(path string) string {
		if slug == "" {
			return ""
		}
		return "/app/" + slug + path
	}
}

// phoneAddress are the addresses of the platform's phones.
var phoneAddress = regexp.MustCompile(`^mobile_app_[a-z0-9_]+$`)

// checkPhone admits the platform's phones only.
func checkPhone(ch platform.Channel) error {
	if ch.Adapter != adapterName || ch.Kind != platform.ChannelPush || !phoneAddress.MatchString(ch.Address) {
		return fmt.Errorf("%w: no phone of the test platform", platform.ErrInvalidChannel)
	}
	return platform.CheckChannel(ch)
}

// phoneChannel is a phone as the command line stores it.
func phoneChannel(address string) platform.Channel { return commandLine(Env{}).phone(address) }

// openTestStore opens the database in dir as serve does.
func openTestStore(ctx context.Context, dir string) (*state, error) {
	return openStore(ctx, dir, peopleOf{adapter: adapterName, check: checkPhone})
}

// commandLine is the program in e; serve runs on a platform that never connects.
func commandLine(e Env) CommandLine {
	program := Program{Version: "dev"}
	return CommandLine{Env: e, Program: program, Adapter: adapterName, CheckChannel: checkPhone, Serve: func(ctx context.Context) int {
		cfg, err := LoadConfig(e, nil)
		if err != nil {
			return StartFailed(e.Stderr, "", err)
		}
		return New(cfg, &fake.Adapter{ID: adapterName, Offers: wholeAdapter().Offers}, program, e.Stderr).Run(ctx)
	}}
}

func run(ctx context.Context, args []string, e Env) int { return commandLine(e).Run(ctx, args) }

// onePhone is the directory of a platform with one phone, the device id. The platform
// derives the phone's address from its name, and may offer another one for a while.
type onePhone struct {
	id string

	mu       sync.Mutex
	name     string
	shown    string // the name given on the platform, which changes no address; "" for name
	offered  string // "" for the address of the name
	starting bool   // the platform cannot tell yet
	away     bool   // the platform cannot be asked
	asked    int    // how often Resolve was asked while starting
}

var _ platform.ChannelDirectory = (*onePhone)(nil)

// set changes p.
func (p *onePhone) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// addressNow is the address of the phone's name; p.mu is held.
func (p *onePhone) addressNow() string {
	return "mobile_app_" + strings.ToLower(strings.ReplaceAll(p.name, " ", "_"))
}

var errAway = errors.New("the platform is away")

// Channels offers the address there is: with the phone behind it, or with none.
func (p *onePhone) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.away {
		return nil, errAway
	}
	ch := phoneChannel(cmp.Or(p.offered, p.addressNow()))
	if ch.Address != p.addressNow() {
		return []platform.ChannelCandidate{{Channel: ch, Name: ch.Address, State: platform.ChannelNoDevice}}, nil
	}
	ch.Binding = p.id
	return []platform.ChannelCandidate{{Channel: ch, Name: cmp.Or(p.shown, p.name), State: platform.ChannelOK}}, nil
}

func (p *onePhone) CheckChannel(ch platform.Channel) error { return checkPhone(ch) }

// Resolve tells what is behind each channel now, as platform.ChannelStatus says.
func (p *onePhone) Resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.away {
		return nil, errAway
	}
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		out[i] = p.resolve(ch)
	}
	return out, nil
}

func (p *onePhone) resolve(ch platform.Channel) platform.ChannelStatus {
	now := p.addressNow()
	switch {
	case p.starting:
		p.asked++
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelUnknown}
	case ch.Binding != "" && ch.Binding != p.id:
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelMissing}
	case ch.Address == now:
		ch.Binding = p.id
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelOK, Name: cmp.Or(p.shown, p.name)}
	case ch.Binding == "":
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelNoDevice}
	}
	ch.Address = now
	return platform.ChannelStatus{Channel: ch, State: platform.ChannelChanged, Name: cmp.Or(p.shown, p.name)}
}
