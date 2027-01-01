// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// A phone is a device of the device registry with an identifier of the Companion App
// (domain mobile_app). Home Assistant gives it the notify service slugify("mobile_app_" +
// name), with the registry's name, which the app sets when it registers and whenever it
// is renamed in the app (update_registration); a name given in Home Assistant's interface
// is name_by_user and changes nothing. Two phones of the same service are no error to Home
// Assistant: the one set up last gets it, silently, and after a reload maybe the other.
// So a service is a phone only while exactly one phone may have it, and a channel is bound
// to its phone by the registry's ID of the device (platform.Channel.Binding).

// appDomain is the integration of the Companion App.
const appDomain = "mobile_app"

// phoneBookTTL bounds how long a view of the registry is used without a change seen
// (device_registry_updated, a new connection): if an event got lost, the next message
// after it reads the registry again.
const phoneBookTTL = 30 * time.Second

// phoneUnsettledTTL is phoneBookTTL for a view that may miss a service: Home Assistant is
// still starting, or a phone's derived service is not offered.
const phoneUnsettledTTL = 5 * time.Second

// phoneLooksAfterChange is how often the phones are looked at again after a change whose
// read missed a phone's service: first after phoneUnsettledTTL, then after twice the wait
// before each time, so about 5, 15, 35 and 75 seconds after the change.
const phoneLooksAfterChange = 4

// phoneChangeWait is the first wait before a third read when changes keep coming.
const phoneChangeWait = 100 * time.Millisecond

// phoneReadTimeout bounds one read of the registry and the services, which callers share.
const phoneReadTimeout = 10 * time.Second

// isPhone tells a device of the Companion App.
func isPhone(d Device) bool {
	return slices.ContainsFunc(d.Identifiers, func(id [2]string) bool { return id[0] == appDomain })
}

// phoneView is the phones of one read of the device registry and of the notify services.
type phoneView struct {
	// byID are the phones by registry ID; a phone with an ID given twice is in neither.
	byID map[string]Device
	// byService are the phones whose names derive a service Home Assistant offers,
	// disabled ones too: Home Assistant may set one up again at any time.
	byService map[string][]Device
	// derived is the service each phone's name derives.
	derived map[string]string
	// strays are the phones whose derived service Home Assistant does not offer, by the
	// letters and digits of that service: the service is not registered yet, the phone
	// has no push, or the derivation is wrong for it.
	strays map[string][]Device
	// starting tells that Home Assistant had not finished starting when the view was
	// read: its registry is complete, its notify services may not be.
	starting bool
}

// newPhoneView is the view of a read.
func newPhoneView(r phoneReading) *phoneView {
	v := newPhoneViewWith(serviceOfName, r.devices, r.services)
	v.starting = r.starting
	return v
}

// ttl is how long v may be used without a change seen: a service registered later fires
// no event of the registry, so a view that misses one is read again soon.
func (v *phoneView) ttl() time.Duration {
	if v.starting || len(v.strays) > 0 {
		return phoneUnsettledTTL
	}
	return phoneBookTTL
}

// newPhoneViewWith is newPhoneView with derive in place of serviceOfName (tests).
func newPhoneViewWith(derive func(string) string, devices []Device, services []string) *phoneView {
	offered := map[string]bool{}
	for _, s := range services {
		offered[s] = true
	}
	v := &phoneView{byID: map[string]Device{}, byService: map[string][]Device{}, derived: map[string]string{}, strays: map[string][]Device{}}
	twice := map[string]bool{}
	for _, d := range devices {
		if !isPhone(d) {
			continue
		}
		if _, ok := v.byID[d.ID]; ok {
			twice[d.ID] = true
		}
		v.byID[d.ID] = d
		s := derive(d.Name)
		v.derived[d.ID] = s
		if offered[s] {
			v.byService[s] = append(v.byService[s], d)
		} else {
			v.strays[alnum(s)] = append(v.strays[alnum(s)], d)
		}
	}
	for id := range twice {
		delete(v.byID, id)
		delete(v.derived, id)
	}
	return v
}

// behind returns the phones that have service, and the others that may have it as far
// as Home-Mandate can tell (strays with the same letters and digits).
func (v *phoneView) behind(service string) (exact, maybe []Device) {
	return v.byService[service], v.strays[alnum(service)]
}

// firstOther is the ID of a device of lists other than id, for ChannelStatus.BlockedBy.
func firstOther(id string, lists ...[]Device) string {
	for _, l := range lists {
		for _, d := range l {
			if d.ID != id {
				return d.ID
			}
		}
	}
	return ""
}

// status is what is behind ch now (platform.ChannelDirectory.Resolve). A bound channel
// is ok while its phone is there, switched on, has the stored service as Home Assistant
// offers it, and no other phone may have it; its phone with another service now is
// changed (nothing follows it: a phone whose service changes is not trusted until an
// administrator chooses it again), also if Home-Mandate does not send to the new one. An unbound one names the one phone of its address, if
// there is exactly one; the core decides whether to bind it. While Home Assistant starts,
// what a service not offered yet decides is unknown, and so is every unbound channel.
func (v *phoneView) status(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch, State: platform.ChannelUnknown}
	if CheckChannel(ch) != nil {
		return st
	}
	if ch.Binding == "" {
		if v.starting {
			return st
		}
		return v.candidateStatus(ch)
	}
	d, ok := v.byID[ch.Binding]
	if !ok {
		st.State = platform.ChannelMissing
		return st
	}
	st.Name = phoneName(d)
	service := v.derived[d.ID]
	switch {
	case d.DisabledBy != "":
		st.State = platform.ChannelMissing
	case service != ch.Address:
		st.State = platform.ChannelChanged
		if ValidNotifyService(service) { // else the status keeps the address stored
			st.Channel.Address = service
		}
	default:
		st.State, st.BlockedBy = v.reached(d, service)
	}
	return st
}

// reached is the state of the phone d, whose name derives service, and the ID of a phone
// in the way if it is ambiguous.
func (v *phoneView) reached(d Device, service string) (platform.ChannelState, string) {
	exact, maybe := v.behind(service)
	offered := slices.ContainsFunc(exact, func(x Device) bool { return x.ID == d.ID })
	switch {
	case v.starting && (!offered || len(exact) == 1 && len(maybe) > 0):
		return platform.ChannelUnknown, ""
	case !offered:
		return platform.ChannelUnsupported, ""
	case len(exact) != 1 || len(maybe) > 0:
		return platform.ChannelAmbiguous, firstOther(d.ID, exact, maybe)
	}
	return platform.ChannelOK, ""
}

// candidateStatus is what is behind the address of ch, whatever it is bound to.
func (v *phoneView) candidateStatus(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch}
	exact, maybe := v.behind(ch.Address)
	switch {
	case len(exact)+len(maybe) > 1:
		st.State, st.BlockedBy = platform.ChannelAmbiguous, firstOther("", exact, maybe)
	case len(exact) == 0 && len(maybe) == 0:
		st.State = platform.ChannelNoDevice
	case len(exact) == 0:
		st.State = platform.ChannelUnsupported
	case exact[0].DisabledBy != "":
		st.State, st.Name = platform.ChannelMissing, phoneName(exact[0])
	default:
		st.State, st.Name, st.Channel.Binding = platform.ChannelOK, phoneName(exact[0]), exact[0].ID
	}
	return st
}

// phoneName is a device's name as Home Assistant shows it: the one given in its interface,
// else the registered one.
func phoneName(d Device) string {
	if d.NameByUser != "" {
		return d.NameByUser
	}
	return d.Name
}

// phoneReading is one read of Home Assistant's phones: the device registry, the notify
// services of the Companion App, and whether Home Assistant was still starting before.
type phoneReading struct {
	devices  []Device
	services []string
	starting bool
}

// phoneRead reads the phones.
type phoneRead func(ctx context.Context) (phoneReading, error)

// readPhones is the phoneRead of src. It asks first whether Home Assistant has finished
// starting: if it had, the services read after it are complete. A read that fails, of
// the configuration too, is none.
func readPhones(src interface {
	GetConfig(ctx context.Context) (HAConfig, error)
	ListDevices(ctx context.Context) ([]Device, error)
	NotifyServices(ctx context.Context) ([]string, error)
}) phoneRead {
	return func(ctx context.Context) (phoneReading, error) {
		cfg, err := src.GetConfig(ctx)
		if err != nil {
			return phoneReading{}, err
		}
		devices, err := src.ListDevices(ctx)
		if err != nil {
			return phoneReading{}, err
		}
		services, err := src.NotifyServices(ctx)
		if err != nil {
			return phoneReading{}, err
		}
		return phoneReading{devices: devices, services: services, starting: cfg.Starting()}, nil
	}
}

// phoneBook keeps the view of the last read (phoneBookTTL); a change of the registry or
// of the connection drops it. Callers that need a view at the same time share one read.
type phoneBook struct {
	read phoneRead
	now  func() time.Time
	// onChange, if set before use, is told of every change seen (invalidate), and again
	// a while after a read that found Home Assistant starting (unsettledTTL) or failed on
	// a connection (retry), so that the phones are looked at once it has started; and a few
	// times more, ever later (phoneLooksAfterChange), after a change whose read missed a
	// phone's service, which Home Assistant registers only after the phone's new name. It
	// must not block.
	onChange func()
	// unsettledTTL and retry are phoneUnsettledTTL and phoneBookTTL; tests shorten them.
	unsettledTTL, retry time.Duration

	mu       sync.Mutex
	view     *phoneView
	services []string
	at       time.Time
	gen      uint64 // changes seen
	inflight *phoneCall
	unread   bool        // a change came in since the last read
	again    *time.Timer // the next look onChange is told of; nil if none
	looks    int         // looks still to come after a change that missed a service
}

// phoneCall is a read in flight that callers wait for.
type phoneCall struct {
	done chan struct{}
	view *phoneView
	err  error
}

func newPhoneBook(read phoneRead) *phoneBook {
	return &phoneBook{read: read, now: time.Now, unsettledTTL: phoneUnsettledTTL, retry: phoneBookTTL}
}

// invalidate drops the view: the registry or the connection changed.
func (b *phoneBook) invalidate() { b.drop(true) }

// lost is invalidate for the end of the connection, which also ends the looks still to
// come: the next connection is told of.
func (b *phoneBook) lost() {
	b.mu.Lock()
	b.looks = 0
	b.lookAgain(0, false)
	b.mu.Unlock()
	b.invalidate()
}

// drop is invalidate for a change; without one it only makes the phones be read again.
func (b *phoneBook) drop(change bool) {
	b.mu.Lock()
	b.gen++
	b.view = nil
	b.unread = b.unread || change
	notify := b.onChange
	b.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// generation counts the changes seen, for tests.
func (b *phoneBook) generation() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

// outdated tells whether there is a view in hand read with other services than services.
func (b *phoneBook) outdated(services []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.view != nil && !slices.Equal(b.services, services)
}

// current returns the view, reading anew if it has none fresh enough; one read serves
// every caller in the meantime. A read that fails is returned and keeps nothing (fail
// closed); a change seen during a read makes it read again (load), so that no caller gets
// a view older than a change.
func (b *phoneBook) current(ctx context.Context) (*phoneView, error) {
	b.mu.Lock()
	if b.view != nil && b.now().Sub(b.at) < b.view.ttl() {
		v := b.view
		b.mu.Unlock()
		return v, nil
	}
	call := b.inflight
	if call == nil {
		call = &phoneCall{done: make(chan struct{})}
		b.inflight = call
		go b.load(context.WithoutCancel(ctx), call)
	}
	b.mu.Unlock()
	select {
	case <-call.done:
		return call.view, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errPhonesChanging means the phones changed during every read phoneReadTimeout left
// time for.
var errPhonesChanging = errors.New("home assistant: the device registry keeps changing")

// load reads for call, again if a change came in meanwhile: at once after the first
// read, then after growing waits, until phoneReadTimeout. The view is built outside the
// lock, which the client's read loop takes too (invalidate).
func (b *phoneBook) load(ctx context.Context, call *phoneCall) {
	ctx, cancel := context.WithTimeout(ctx, phoneReadTimeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		if attempt > 1 {
			select {
			case <-time.After(min(phoneChangeWait<<(attempt-2), time.Second)):
			case <-ctx.Done():
			}
		}
		gen := b.generation()
		r, err := b.read(ctx)
		if err != nil {
			if attempt > 0 && ctx.Err() != nil {
				err = errors.Join(errPhonesChanging, err)
			}
			b.finish(call, nil, nil, gen, err)
			return
		}
		if b.finish(call, newPhoneView(r), r.services, gen, nil) {
			return
		}
	}
}

// finish ends call with view, read with services at generation gen, or with err; it
// reports false and ends nothing if a change came in since gen.
func (b *phoneBook) finish(call *phoneCall, view *phoneView, services []string, gen uint64, err error) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil && b.gen != gen {
		return false
	}
	if err == nil {
		b.view, b.services, b.at = view, slices.Clone(services), b.now()
	}
	call.view, call.err = view, err
	b.inflight = nil
	change := b.unread
	b.unread = false
	switch {
	case err == nil && view.starting:
		b.lookAgain(b.unsettledTTL, true)
	case err == nil && !change && b.again != nil:
		// Read for someone else before the next look, which is still to come: only a look
		// tells of a service that is there now.
	case err == nil && len(view.strays) > 0:
		b.lookForService(change)
	case err != nil && !errors.Is(err, ErrDisconnected) && !errors.Is(err, ErrStopped):
		b.lookAgain(b.retry, true) // without a connection, the next one is told of
	default:
		b.looks = 0
		b.lookAgain(0, false)
	}
	close(call.done)
	return true
}

// lookForService sets the next look after a read that missed a phone's service, if one is
// left: a change starts them anew, and they end, since a phone without push never has a
// service. b.mu is held.
func (b *phoneBook) lookForService(change bool) {
	if change {
		b.looks = phoneLooksAfterChange
	}
	if b.looks == 0 {
		return
	}
	b.lookAgain(b.unsettledTTL<<(phoneLooksAfterChange-b.looks), false)
	b.looks--
}

// lookAgain replaces the next look by one after wait, none for 0, which counts as a change
// or not (drop); b.mu is held.
func (b *phoneBook) lookAgain(wait time.Duration, change bool) {
	if b.again != nil {
		b.again.Stop()
		b.again = nil
	}
	if wait > 0 && b.onChange != nil {
		var t *time.Timer
		t = time.AfterFunc(wait, func() {
			b.mu.Lock()
			replaced := b.again != t
			if !replaced {
				b.again = nil
			}
			b.mu.Unlock()
			if !replaced {
				b.drop(change)
			}
		})
		b.again = t
	}
}
