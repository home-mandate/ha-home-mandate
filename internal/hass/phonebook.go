// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"regexp"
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
	// derived is the service each phone's name derives, if any.
	derived map[string]string
	// unsure are the phones whose names derive no service exactly but tell enough to
	// block some (mayBlock), with their skeletons; strays are phones whose derived
	// service Home Assistant does not offer, by the letters and digits of that service:
	// the derivation may be wrong for them, or they have no push.
	unsure []unsurePhone
	strays map[string][]Device
}

type unsurePhone struct {
	d       Device
	pattern *regexp.Regexp
}

// newPhoneView is the view of devices and Home Assistant's notify services.
func newPhoneView(devices []Device, services []string) *phoneView {
	return newPhoneViewWith(serviceOfName, devices, services)
}

// newPhoneViewWith is newPhoneView with derive in place of serviceOfName (tests).
func newPhoneViewWith(derive func(string) (string, bool), devices []Device, services []string) *phoneView {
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
		s, ok := derive(d.Name)
		switch {
		case !ok:
			if sk := slugSkeleton(d.Name); sk.distinct {
				v.unsure = append(v.unsure, unsurePhone{d: d, pattern: sk.pattern})
			}
		case offered[s]:
			v.derived[d.ID] = s
			v.byService[s] = append(v.byService[s], d)
		default:
			v.derived[d.ID] = s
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
// as Home-Mandate can tell (unsure names, strays with the same letters and digits).
func (v *phoneView) behind(service string) (exact, maybe []Device) {
	a := alnum(service)
	for _, u := range v.unsure {
		if u.pattern.MatchString(a) {
			maybe = append(maybe, u.d)
		}
	}
	return v.byService[service], append(maybe, v.strays[a]...)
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
// administrator chooses it again). An unbound one names the one phone of its address, if
// there is exactly one; the core decides whether to bind it.
func (v *phoneView) status(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch, State: platform.ChannelUnknown}
	if CheckChannel(ch) != nil {
		return st
	}
	if ch.Binding == "" {
		return v.unboundStatus(ch)
	}
	d, ok := v.byID[ch.Binding]
	if !ok {
		st.State = platform.ChannelMissing
		return st
	}
	st.Name = phoneName(d)
	service, derived := v.derived[d.ID]
	switch {
	case d.DisabledBy != "":
		st.State = platform.ChannelMissing
	case !derived || !ValidNotifyService(service):
		st.State = platform.ChannelUnsupported
	case service != ch.Address:
		st.State, st.Channel.Address = platform.ChannelChanged, service
	case !slices.ContainsFunc(v.byService[service], func(x Device) bool { return x.ID == d.ID }):
		st.State = platform.ChannelUnsupported // Home Assistant does not offer its service
	default:
		exact, maybe := v.behind(service)
		if len(exact) != 1 || len(maybe) > 0 {
			st.State, st.BlockedBy = platform.ChannelAmbiguous, firstOther(d.ID, exact, maybe)
			return st
		}
		st.State = platform.ChannelOK
	}
	return st
}

func (v *phoneView) unboundStatus(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch}
	exact, maybe := v.behind(ch.Address)
	switch {
	case len(exact)+len(maybe) > 1 || len(exact) == 1 && v.byID[exact[0].ID].ID == "":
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

// phoneRead reads the device registry and the notify services of the Companion App.
type phoneRead func(ctx context.Context) ([]Device, []string, error)

// readPhones is the phoneRead of src.
func readPhones(src interface {
	ListDevices(ctx context.Context) ([]Device, error)
	NotifyServices(ctx context.Context) ([]string, error)
}) phoneRead {
	return func(ctx context.Context) ([]Device, []string, error) {
		devices, err := src.ListDevices(ctx)
		if err != nil {
			return nil, nil, err
		}
		services, err := src.NotifyServices(ctx)
		if err != nil {
			return nil, nil, err
		}
		return devices, services, nil
	}
}

// phoneBook keeps the view of the last read (phoneBookTTL); a change of the registry or
// of the connection drops it. Callers that need a view at the same time share one read.
type phoneBook struct {
	read phoneRead
	now  func() time.Time
	// onChange, if set before use, is told of every change seen (invalidate); it must
	// not block.
	onChange func()

	mu       sync.Mutex
	view     *phoneView
	services []string
	at       time.Time
	gen      uint64 // changes seen
	inflight *phoneCall
}

// phoneCall is a read in flight that callers wait for.
type phoneCall struct {
	done chan struct{}
	view *phoneView
	err  error
}

func newPhoneBook(read phoneRead) *phoneBook {
	return &phoneBook{read: read, now: time.Now}
}

// invalidate drops the view: the registry or the connection changed.
func (b *phoneBook) invalidate() {
	b.mu.Lock()
	b.gen++
	b.view = nil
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

// offers tells whether the view in hand was read with exactly services.
func (b *phoneBook) offers(services []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.view != nil && slices.Equal(b.services, services)
}

// current returns the view, reading anew if it has none fresh enough; one read serves
// every caller in the meantime. A read that fails is returned and keeps nothing (fail
// closed); a change seen during a read makes it read once more, and a view read while
// changes keep coming is used once, not kept.
func (b *phoneBook) current(ctx context.Context) (*phoneView, error) {
	b.mu.Lock()
	if b.view != nil && b.now().Sub(b.at) < phoneBookTTL {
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

// load reads for call, once more if a change came in meanwhile.
func (b *phoneBook) load(ctx context.Context, call *phoneCall) {
	ctx, cancel := context.WithTimeout(ctx, phoneReadTimeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		b.mu.Lock()
		gen := b.gen
		b.mu.Unlock()
		devices, services, err := b.read(ctx)
		b.mu.Lock()
		if err != nil {
			call.err = err
		} else {
			call.view = newPhoneView(devices, services)
			if b.gen == gen {
				b.view, b.services, b.at = call.view, slices.Clone(services), b.now()
			} else if attempt == 0 {
				b.mu.Unlock()
				continue
			}
		}
		b.inflight = nil
		b.mu.Unlock()
		close(call.done)
		return
	}
}
