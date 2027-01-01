// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The checks of the parts that reach people: Notifier, Board and ChannelDirectory.

// The keys of the checks have the form of the core's: a word and a random number in
// hexadecimal. An adapter may take keys of that form only.
const (
	keyA      = "hm_request_00112233445566778899aabbccddeeff"
	keyB      = "hm_request_ffeeddccbbaa99887766554433221100"
	hintA     = "hm_approval_00112233445566778899aabbccddeeff"
	hintB     = "hm_approval_ffeeddccbbaa99887766554433221100"
	approveID = "HM_APPROVE_00112233445566778899aabbccddeeff"
	denyID    = "HM_DENY_00112233445566778899aabbccddeeff"
)

// message is a question with two choices.
func message(key, body string) platform.Message {
	return platform.Message{Key: key, Title: "Approval needed", Body: body, Link: "https://gateway.example.org/requests",
		Choices: []platform.Choice{{ID: approveID, Label: "Allow"}, {ID: denyID, Label: "Deny", Destructive: true}}}
}

// hint is a message for the board.
func hint(body string) platform.Message {
	return platform.Message{Title: "Approval needed", Body: body}
}

// notifier skips a check of an adapter without a Notifier and checks the hooks of one.
func (e *env) notifier() {
	e.Helper()
	e.offered("Notifier", e.Adapter.Parts().Notifier != nil, map[string]bool{"Channel": e.Channel != platform.Channel{}, "Shown": e.Shown != nil,
		"Press": e.Press != nil, "Person": e.Person != ""})
	e.running()
}

// send sends m, which the device must show.
func (e *env) send(m platform.Message) {
	e.Helper()
	if err := e.parts.Notifier.Send(context.Background(), e.Channel, m); err != nil {
		e.Fatalf("Send: %v", err)
	}
}

// shows checks that the device shows exactly the messages with these bodies.
func (e *env) shows(when string, bodies ...string) {
	e.Helper()
	var got []string
	for _, m := range e.Shown() {
		got = append(got, m.Body)
	}
	slices.Sort(got)
	if !slices.Equal(got, bodies) {
		e.Errorf("%s the device shows %q, want %q", when, got, bodies)
	}
}

// A message arrives as it is; one with the same key replaces it, Clear removes it.
func checkNotifier(e *env) {
	e.notifier()
	want := message(keyA, "1st")
	e.send(want)
	if got := e.Shown(); len(got) != 1 || got[0].Key != want.Key || got[0].Title != want.Title || got[0].Body != want.Body || !slices.EqualFunc(got[0].Choices, want.Choices, sameChoice) {
		e.Errorf("the device shows %+v, want %+v", got, want)
	}
	e.send(message(keyB, "2nd"))
	e.shows("after a message with another key", "1st", "2nd")
	e.send(message(keyA, "3rd"))
	e.shows("after a message with the key of the first", "2nd", "3rd")
	for _, when := range []string{"after Clear", "after Clear of a message that is gone"} {
		if err := e.parts.Notifier.Clear(context.Background(), e.Channel, keyA); err != nil {
			e.Errorf("%s: %v", when, err)
		}
		e.shows(when, "2nd")
	}
}

// sameChoice reports whether the device shows a choice as the core sent it. A platform
// without a style for a destructive one shows it like the others (platform.Choice).
func sameChoice(shown, sent platform.Choice) bool {
	return shown.ID == sent.ID && shown.Label == sent.Label && (sent.Destructive || !shown.Destructive)
}

// What the contract does not admit is refused and reaches nobody.
func checkNotifierRefuses(e *env) {
	e.notifier()
	e.send(message(keyB, "stays"))
	ctx, n := context.Background(), e.parts.Notifier
	for what, ch := range e.wrongChannels() {
		if err := n.Send(ctx, ch, message(keyA, "wrong")); err == nil {
			e.Errorf("Send takes a channel with %s", what)
		}
		if err := n.Clear(ctx, ch, keyB); err == nil {
			e.Errorf("Clear takes a channel with %s", what)
		}
	}
	unbound := e.Channel
	unbound.Binding = ""
	if err := n.Send(ctx, unbound, message(keyA, "wrong")); !errors.Is(err, platform.ErrUnreachableChannel) {
		e.Errorf("Send to a channel without a binding: %v, want ErrUnreachableChannel", err)
	}
	for what, m := range wrongMessages() {
		if err := n.Send(ctx, e.Channel, m); err == nil {
			e.Errorf("Send takes a message with %s", what)
		}
	}
	for _, key := range wrongKeys() {
		if err := n.Clear(ctx, e.Channel, key); err == nil {
			e.Errorf("Clear takes the key %q", key)
		}
	}
	e.shows("after messages that were refused", "stays")
}

// wrongChannels are channels the adapter cannot deliver to, by what is wrong with them.
func (e *env) wrongChannels() map[string]platform.Channel {
	out := map[string]platform.Channel{}
	for what, change := range map[string]func(*platform.Channel){
		"another adapter":      func(ch *platform.Channel) { ch.Adapter += "x" },
		"an unknown kind":      func(ch *platform.Channel) { ch.Kind = "pigeon" },
		"no address":           func(ch *platform.Channel) { ch.Address = "" },
		"a space in it":        func(ch *platform.Channel) { ch.Address += " " },
		"an address too long":  func(ch *platform.Channel) { ch.Address += strings.Repeat("a", platform.MaxAddressLength) },
		"an unknown address":   func(ch *platform.Channel) { ch.Address += "x" },
		"another binding":      func(ch *platform.Channel) { ch.Binding += "x" },
		"a control in binding": func(ch *platform.Channel) { ch.Binding += "\n" },
	} {
		ch := e.Channel
		change(&ch)
		out[what] = ch
	}
	return out
}

// wrongKeys are keys of no message.
func wrongKeys() []string {
	return []string{"", "no key", "no-key", "k\n", "schlüssel", strings.Repeat("k", platform.MaxKeyLength+1)}
}

// wrongMessages are messages the contract does not admit, by what is wrong with them.
func wrongMessages() map[string]platform.Message {
	long := strings.Repeat("ü", platform.MaxMessageText+1)
	out := map[string]platform.Message{}
	for what, change := range map[string]func(*platform.Message){
		"no body":                  func(m *platform.Message) { m.Body = "" },
		"a body too long":          func(m *platform.Message) { m.Body = long },
		"a body that is not UTF-8": func(m *platform.Message) { m.Body = "\xff" },
		"a title too long":         func(m *platform.Message) { m.Title = long },
		"a choice without label":   func(m *platform.Message) { m.Choices[0].Label = "" },
		"a choice without ID":      func(m *platform.Message) { m.Choices[0].ID = "" },
		"the same choice twice":    func(m *platform.Message) { m.Choices[1].ID = m.Choices[0].ID },
		"too many choices": func(m *platform.Message) {
			m.Choices = append(m.Choices, platform.Choice{ID: "C", Label: "C"}, platform.Choice{ID: "D", Label: "D"})
		},
		"a link to another app": func(m *platform.Message) { m.Link = "app://gateway.example.org" },
		"a link too long":       func(m *platform.Message) { m.Link += strings.Repeat("a", platform.MaxLinkLength) },
	} {
		m := message(keyA, "wrong")
		change(&m)
		out[what] = m
	}
	for _, key := range wrongKeys()[1:] { // a message may have none
		out["the key "+key] = message(key, "wrong")
	}
	return out
}

// An answer names the adapter, the person and exactly the choice.
func checkAnswers(e *env) {
	e.notifier()
	e.send(message(keyA, "1st"))
	e.Press(e.Person, denyID)
	e.wait("the answer", func(c *core) bool { return len(c.answers) > 0 })
	want := platform.Answer{Adapter: e.Channel.Adapter, User: e.Person, Choice: denyID}
	e.core.read(func(c *core) {
		if len(c.answers) != 1 || c.answers[0] != want {
			e.Errorf("answers %+v, want one %+v", c.answers, want)
		}
	})
}

// A message removed without an answer names the adapter, the person and the key.
func checkDismissals(e *env) {
	e.notifier()
	if e.Dismiss == nil {
		e.Skip("Platform.Dismiss is missing: the adapter was not checked for dismissals")
	}
	e.send(message(keyB, "2nd"))
	e.Dismiss(e.Person, keyB)
	e.wait("the dismissal", func(c *core) bool { return len(c.dismissals) > 0 })
	gone := platform.Dismissal{Adapter: e.Channel.Adapter, User: e.Person, Key: keyB}
	e.core.read(func(c *core) {
		if len(c.dismissals) != 1 || c.dismissals[0] != gone {
			e.Errorf("dismissals %+v, want one %+v", c.dismissals, gone)
		}
	})
}

// hints checks that the board shows exactly these bodies by key.
func (e *env) hints(when string, want map[string]string) {
	e.Helper()
	got := e.Hints()
	same := len(got) == len(want)
	for key, body := range want {
		same = same && got[key].Body == body
	}
	if !same {
		e.Errorf("%s the board shows %+v, want %v", when, got, want)
	}
}

func checkBoard(e *env) {
	e.offered("Board", e.Adapter.Parts().Board != nil, map[string]bool{"Hints": e.Hints != nil})
	e.running()
	ctx, b := context.Background(), e.parts.Board
	ring := func(key, body string) {
		e.Helper()
		if err := b.Ring(ctx, key, hint(body)); err != nil {
			e.Fatalf("Ring: %v", err)
		}
	}
	ring(hintA, "1st")
	ring(hintB, "2nd")
	ring(hintA, "3rd")
	e.hints("after Ring", map[string]string{hintA: "3rd", hintB: "2nd"})
	left, err := b.Leftovers(ctx)
	slices.Sort(left)
	if err != nil || !slices.Equal(left, []string{hintA, hintB}) {
		e.Errorf("Leftovers = %q, %v, want both hints", left, err)
	}
	for range 2 { // one that is gone already is no error
		if err := b.Clear(ctx, hintA); err != nil {
			e.Errorf("Clear: %v", err)
		}
	}
	for what, err := range map[string]error{
		"a hint with choices":   b.Ring(ctx, hintA, message("", "wrong")),
		"a hint without a body": b.Ring(ctx, hintA, hint("")),
		"a hint without a key":  b.Ring(ctx, "", hint("wrong")),
		"a hint with a bad key": b.Ring(ctx, "no key\n", hint("wrong")),
	} {
		if err == nil {
			e.Errorf("Ring takes %s", what)
		}
	}
	e.hints("after Clear and hints that were refused", map[string]string{hintB: "2nd"})
}

// channels skips a check of an adapter without a ChannelDirectory.
func (e *env) channels() {
	e.Helper()
	parts := e.Adapter.Parts()
	e.offered("ChannelDirectory", parts.Channels != nil, map[string]bool{"Channel": e.Channel != platform.Channel{}})
	e.running()
}

func checkChannels(e *env) {
	e.channels()
	ctx, d := context.Background(), e.parts.Channels
	household, err := e.parts.Identity.HouseholdPersons(ctx)
	if err != nil {
		e.Fatalf("HouseholdPersons: %v", err)
	}
	list, err := d.Channels(ctx, household)
	if err != nil {
		e.Fatalf("Channels: %v", err)
	}
	if !slices.ContainsFunc(list, func(c platform.ChannelCandidate) bool { return c.Channel == e.Channel && c.Choosable() }) {
		e.Errorf("Channels lacks Platform.Channel %+v: %+v", e.Channel, list)
	}
	for i, c := range list {
		e.candidate(c, household)
		if slices.ContainsFunc(list[:i], func(o platform.ChannelCandidate) bool { return platform.SameDevice(o.Channel, c.Channel) }) {
			e.Errorf("Channels lists %q twice", c.Channel.Address)
		}
	}
	if list, err = d.Channels(ctx, nil); err != nil {
		e.Errorf("Channels without a household: %v", err)
	}
	for _, c := range list {
		if c.Owner != "" {
			e.Errorf("Channels names the owner %q, who is not in the household the core counts", c.Owner)
		}
	}
	for what, ch := range e.wrongChannels() {
		if what != "an unknown address" && what != "another binding" && d.CheckChannel(ch) == nil { // those need the platform
			e.Errorf("CheckChannel takes a channel with %s", what)
		}
	}
}

// candidate checks one candidate of Channels.
func (e *env) candidate(c platform.ChannelCandidate, household []platform.HouseholdPerson) {
	e.Helper()
	if err := platform.CheckCandidate(c); err != nil {
		e.Errorf("%+v: %v", c, err)
	}
	if err := e.parts.Channels.CheckChannel(c.Channel); err != nil {
		e.Errorf("CheckChannel refuses the adapter's own channel %+v: %v", c.Channel, err)
	}
	if c.Owner != "" && !slices.ContainsFunc(household, func(p platform.HouseholdPerson) bool { return p.Subject == c.Owner }) {
		e.Errorf("the owner %q of %q is not in the household", c.Owner, c.Channel.Address)
	}
}

// Resolve answers for every channel, in the order asked, with the same adapter and kind.
func checkChannelStatus(e *env) {
	e.channels()
	gone, unbound := e.Channel, e.Channel
	gone.Binding += "x"
	unbound.Binding = ""
	asked := []platform.Channel{gone, e.Channel, unbound, e.Channel}
	got, err := e.parts.Channels.Resolve(context.Background(), asked)
	if err != nil || len(got) != len(asked) {
		e.Fatalf("Resolve of %d channels: %d, %v", len(asked), len(got), err)
	}
	for i, st := range got {
		if !st.State.Valid() || st.State == platform.ChannelNeedsChoice {
			e.Errorf("channel %d: the state %q is none of an adapter", i, st.State)
		}
		if err := platform.CheckChannel(st.Channel); err != nil || st.Channel.Adapter != asked[i].Adapter || st.Channel.Kind != asked[i].Kind {
			e.Errorf("channel %d: %+v for %+v: %v", i, st.Channel, asked[i], err)
		}
	}
	for _, i := range []int{1, 2, 3} {
		if got[i].State != platform.ChannelOK || got[i].Channel != e.Channel {
			e.Errorf("channel %d: %+v, want %+v in state %s", i, got[i], e.Channel, platform.ChannelOK)
		}
	}
	if got[0].State == platform.ChannelOK {
		e.Error("a channel whose device is gone is in state ok")
	}
	if none, err := e.parts.Channels.Resolve(context.Background(), nil); err != nil || len(none) != 0 {
		e.Errorf("Resolve of no channel: %+v, %v", none, err)
	}
}
