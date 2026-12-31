// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func atHome() platform.Home {
	return platform.Home{TimeZone: "Europe/Berlin", Language: "de", Country: "DE", Units: map[string]string{"temperature": "°C"}, Version: "1"}
}

func running(t *testing.T, a platform.Adapter, h platform.Host) (cancel func(), done <-chan error) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- a.Run(ctx, h) }()
	t.Cleanup(stop)
	return stop, ended
}

// A whole adapter: the connection comes, goes and comes back, answers and dismissals
// arrive, each message through JSON.
func TestAdapterSendsWhatTheTestTellsIt(t *testing.T) {
	own := platform.Account{Subject: "own"}
	next := base()
	next.Rev = 5
	answer, dismissal := platform.Answer{Adapter: "fake", User: "u", Choice: "c"}, platform.Dismissal{Adapter: "fake", User: "u", Key: "k"}
	a := &Adapter{Script: Connects(base(), atHome(), own)}
	h := newRecorder()
	cancel, done := running(t, AdapterJSON(t, a), h)
	if err := a.Send(t.Context(), Step{Channels: true}, Step{Answer: &answer}, Step{Dismissal: &dismissal}, Goes(4)); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(t.Context(), Connects(next, atHome(), own)...); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
	if err := a.Send(t.Context(), Step{Home: &platform.Home{}}); err != nil { // it does not stop
		t.Error(err)
	}
	want := []any{
		platform.Status{Connected: true, Behind: 3, Missed: 3}, atHome(), own, base(), "channels", answer, dismissal,
		platform.Status{Behind: 4, Missed: 4}, platform.Status{Connected: true, Behind: 5, Missed: 5}, atHome(), own, next, platform.Home{}}
	if got := h.messages(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages\n%+v\nwant\n%+v", got, want)
	}
}

func TestAdapterEndsAsTold(t *testing.T) {
	a := &Adapter{}
	a.End(Refused())
	a.End(errors.New("too late"))
	_, done := running(t, a, newRecorder())
	if err := <-done; !errors.Is(err, platform.ErrCredentialsRefused) {
		t.Errorf("Run = %v", err)
	}
}

func TestAStuckAdapterReturnsOnlyWhenReleased(t *testing.T) {
	release := make(chan struct{})
	a := &Adapter{Stuck: release}
	cancel, done := running(t, a, newRecorder())
	if err := a.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		t.Errorf("Run = %v before it was released", err)
	default:
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
}

func TestSendEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (&Adapter{}).Send(ctx, Goes(1)); !errors.Is(err, context.Canceled) {
		t.Errorf("Send without Run = %v", err)
	}
	a := &Adapter{}
	running(t, a, newRecorder())
	if err := a.Send(t.Context(), Step{}); err == nil {
		t.Error("an empty step was sent")
	}
}

func TestAdapterHasAName(t *testing.T) {
	if n := (&Adapter{}).Name(); n != DefaultAdapter {
		t.Errorf("name %q", n)
	}
	a := &Adapter{ID: "knx", Offers: platform.Parts{Executor: NewExecutor(), Identity: NewIdentity(nil, nil)}}
	if _, err := platform.CheckAdapter(AdapterJSON(t, a)); err != nil || a.Name() != "knx" {
		t.Errorf("%q: %v", a.Name(), err)
	}
	if p := AdapterJSON(t, &Adapter{}).Parts(); !reflect.DeepEqual(p, platform.Parts{}) {
		t.Errorf("parts of an empty adapter: %+v", p)
	}
}

func TestPartsThroughJSON(t *testing.T) {
	ctx := t.Context()
	ch := platform.Channel{Adapter: DefaultAdapter, Kind: platform.ChannelPush, Address: "phone"}
	bound := ch
	bound.Binding = "dev-1"
	notifier := &Notifier{}
	p := AdapterJSON(t, &Adapter{Offers: platform.Parts{Executor: NewExecutor(), Identity: NewIdentity([]platform.Person{{Subject: "u"}}, nil), Notifier: notifier,
		Channels: Channels{Devices: []platform.ChannelCandidate{{Channel: bound, Name: "Phone"}}}}}).Parts()
	if people, err := p.Identity.Persons(ctx); err != nil || len(people) != 1 {
		t.Errorf("persons %v, %v", people, err)
	}
	if err := errors.Join(p.Notifier.Send(ctx, bound, platform.Message{Key: "k", Body: "b"}), p.Notifier.Clear(ctx, bound, "k"), p.Channels.CheckChannel(bound)); err != nil {
		t.Error(err)
	}
	if len(notifier.Sent()) != 1 || len(notifier.Cleared()) != 1 {
		t.Errorf("sent %v, cleared %v", notifier.Sent(), notifier.Cleared())
	}
	if list, err := p.Channels.Channels(ctx, nil); err != nil || len(list) != 1 {
		t.Errorf("channels %v, %v", list, err)
	}
	moved, other := bound, ch
	moved.Binding, other.Address = "dev-2", "another"
	found, err := p.Channels.Resolve(ctx, []platform.Channel{ch, bound, moved, other})
	if err != nil || len(found) != 4 || found[0].Channel != bound || found[0].State != platform.ChannelOK || found[1].State != platform.ChannelOK ||
		found[2].State != platform.ChannelMissing || found[3].State != platform.ChannelNoDevice {
		t.Errorf("resolved %+v, %v", found, err)
	}
	if _, err := p.Channels.Resolve(ctx, []platform.Channel{{}}); err == nil {
		t.Error("an invalid channel was resolved")
	}
}

func TestDirectoryOnlyDropsTheRest(t *testing.T) {
	h := newRecorder()
	a := &Adapter{Script: append(Connects(base(), atHome(), platform.Account{Subject: "own"}), Step{Channels: true},
		Step{Answer: &platform.Answer{}}, Step{Dismissal: &platform.Dismissal{}})}
	running(t, a, DirectoryOnly(h))
	if err := a.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.messages(); len(got) != 2 {
		t.Errorf("messages %+v, want the status and the snapshot", got)
	}
}

func TestHostileHomesAreNotTaken(t *testing.T) {
	for name, h := range HostileHomes() {
		got, rejected := platform.CheckHome(h)
		if len(rejected) == 0 || (got.TimeZone != "") != (name == "units and version") || got.Units[platform.UnitTemperature] == "\u202eC°" || len(got.Version) > platform.MaxVersionBytes {
			t.Errorf("%s: %+v, left out %v", name, got, rejected)
		}
	}
}
