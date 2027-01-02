// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits of messages, as the phone apps of today's adapter take them.
const (
	MaxMessageText   = 1000 // runes of a title, a body and the label of a choice, UTF-8
	MaxChoices       = 3    // choices of one message
	MaxKeyLength     = 80   // key of a message and ID of a choice: letters, digits and _ of ASCII
	MaxLinkLength    = 512  // bytes of a link
	MaxAddressLength = 255  // address of a channel, printable ASCII without space
)

// ChannelKind is how a channel reaches a person.
type ChannelKind string

// The kinds of channels.
const (
	// ChannelPush is an app on a person's phone or another device of theirs, which shows
	// a message at once and can offer its choices.
	ChannelPush ChannelKind = "push"
)

// Channel is where a message reaches one person: a device of theirs through one adapter.
// The core keeps channels with the person's settings; the adapter names the address.
type Channel struct {
	// Adapter names the adapter that delivers the message, e.g. "hass". An answer counts
	// only from an adapter a request was sent over.
	Adapter string      `json:"adapter"`
	Kind    ChannelKind `json:"kind"`
	// Address is the device as the adapter knows it, e.g. a notify service of Home
	// Assistant's Companion App. Opaque to the core.
	Address string `json:"address"`
	// Binding, if set, is the adapter's own lasting identity of the device behind Address,
	// e.g. the ID of Home Assistant's device registry. A platform may move an address to
	// another device (a phone renamed, another registered with the same name): the
	// adapter checks before every message that Address still reaches the bound device,
	// and sends nothing otherwise (ChannelChanged, ChannelAmbiguous). The core keeps a binding with the
	// channel and hands it back unchanged, opaque like Address; it takes a binding only
	// from the adapter (ChannelCandidate, ChannelStatus). Empty: not bound yet. Printable
	// ASCII without space, within MaxAddressLength.
	Binding string `json:"binding,omitempty"`
}

// SameDevice tells whether a and b name the same device of one adapter: the same
// adapter, kind and address, whatever their bindings. A person has a device once.
func SameDevice(a, b Channel) bool {
	return a.Adapter == b.Adapter && a.Kind == b.Kind && a.Address == b.Address
}

// Choice is an answer a person can give to a message, e.g. a button. The adapter reports
// a choice made as an Answer with ID. A choice needs the person to unlock the device where
// the platform can ask for it: whoever holds a locked phone must not be able to answer.
// Destructive asks for the platform's style of an answer that refuses or removes something;
// a platform without one shows the choice like the others.
type Choice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Destructive bool   `json:"destructive"`
}

// Message is a notification for a person, optionally with choices. Its texts are the
// core's, in the person's language; untrusted parts are cleaned before.
type Message struct {
	// Key, if set, names the message on the device: a later message with the same key
	// replaces it, Clear removes it, and the adapter reports a Dismissal with it.
	Key   string `json:"key"`
	Title string `json:"title"`
	// Body is the text; it may span lines.
	Body    string   `json:"body"`
	Choices []Choice `json:"choices"`
	// Link is what a tap on the message opens (ValidLink); empty opens the app.
	Link string `json:"link"`
	// Sticky keeps the message on the device when it is tapped, where the platform can.
	Sticky bool `json:"sticky"`
}

// Notifier delivers messages to people. Send returns once the platform took the message
// or refused it; Clear removes the message with key from the device behind ch, choices
// included, and a message that is gone already is no error. Both refuse a channel or a
// message that does not pass CheckChannel and CheckMessage, or that the adapter cannot
// deliver (another adapter, an address it does not have): an adapter's checks may refuse
// more than the contract's, never less.
// Before each message the adapter makes sure that the channel is bound and reaches its
// device now (ChannelDirectory.Resolve, state ChannelOK): else nothing is sent and the
// error wraps ErrUnreachableChannel. They may be called from any goroutine.
type Notifier interface {
	Send(ctx context.Context, ch Channel, m Message) error
	Clear(ctx context.Context, ch Channel, key string) error
}

// Board shows a hint that belongs to nobody in particular in the platform's own interface,
// e.g. Home Assistant's notification bell, which every user of the platform sees: it says
// where to look, never what a request is about. A message on the board has no choices, and
// Ring refuses one that has.
// Ring shows or replaces the hint key, Clear removes it, and Leftovers lists the keys of
// the hints of approval requests still shown, e.g. after a crash, so that the core can
// remove them. Keys are the core's and have the form of Message.Key, never empty; an
// adapter refuses any other. An adapter without a board leaves the hint to the gateway's
// own interface.
type Board interface {
	Ring(ctx context.Context, key string, m Message) error
	Clear(ctx context.Context, key string) error
	Leftovers(ctx context.Context) ([]string, error)
}

// Answer is a choice a person made on a message, as the adapter reports it. User is the
// platform's ID of the person whose device answered, as the platform authenticated it, never
// taken from the message; empty if the platform did not say. An answer without one approves
// nothing: it ends the request it is for as refused, whatever the choice. Choice is the
// choice's ID as the platform reported it. Both are untrusted: the core takes an answer only
// from an adapter it sent the message over, and only an exact ID of a choice it is waiting
// for.
type Answer struct {
	Adapter string `json:"adapter"`
	User    string `json:"user"`
	Choice  string `json:"choice"`
}

// Dismissal is a message with Key that a person removed from their device without
// answering, as the adapter reports it; untrusted like an Answer.
type Dismissal struct {
	Adapter string `json:"adapter"`
	User    string `json:"user"`
	Key     string `json:"key"`
}

// Inbox is the core as it takes answers and dismissals. Its methods may be called from any
// goroutine, also from the adapter's own read loop: unlike Host's Directory and Changed
// they never call the adapter's Parts before they return, and they do not wait for the
// platform.
//
// Answer.Adapter and Dismissal.Adapter are set by the adapter itself, which today runs in
// the gateway's process. Once adapters run in processes of their own, the host must set
// the adapter from the connection the answer came over, not take it from the adapter. A
// user ID is only meaningful within its adapter: the core binds an answer to a person by
// the pair of adapter and user (a login of its sign-in source), never by the user ID
// alone.
type Inbox interface {
	Answered(Answer)
	Dismissed(Dismissal)
}

// Why a channel or a message is refused.
var (
	ErrInvalidChannel = errors.New("platform: invalid channel")
	ErrInvalidMessage = errors.New("platform: invalid message")
	// ErrUnreachableChannel: the adapter cannot confirm now that the channel reaches its
	// device (a state other than ChannelOK), so it sends nothing.
	ErrUnreachableChannel = errors.New("platform: the channel does not reach its device now")
	// ErrUncheckedChannel is an ErrUnreachableChannel that says nothing about the device:
	// the adapter could not ask the platform, or it could not tell yet (ChannelUnknown).
	ErrUncheckedChannel = fmt.Errorf("%w: not checked", ErrUnreachableChannel)
)

// CheckChannel returns nil if ch has the shape of the contract, else ErrInvalidChannel
// wrapped with the field: the adapter a term within MaxTermLength, a known kind, an
// address of printable ASCII without space within MaxAddressLength, and a binding of the
// same form or none.
func CheckChannel(ch Channel) error {
	field := ""
	switch {
	case !identifier(ch.Adapter, MaxTermLength):
		field = "adapter"
	case ch.Kind != ChannelPush:
		field = "kind"
	case !identifier(ch.Address, MaxAddressLength):
		field = "address"
	case ch.Binding != "" && !identifier(ch.Binding, MaxAddressLength):
		field = "binding"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidChannel, field)
}

// CheckMessage returns nil if m has the shape of the contract, else ErrInvalidMessage
// wrapped with the field: a body, title, body and labels of valid UTF-8 within
// MaxMessageText runes, at most MaxChoices choices, each with a label and an ID of 1 to
// MaxKeyLength letters, digits or _ of ASCII and no two the same, a key of the same form or none, and a link
// that ValidLink admits or none. CheckMessage does not change m.
func CheckMessage(m Message) error {
	if field := checkMessage(m); field != "" {
		return fmt.Errorf("%w: %s", ErrInvalidMessage, field)
	}
	return nil
}

func checkMessage(m Message) string {
	switch {
	case m.Body == "" || !messageText(m.Body):
		return "body"
	case !messageText(m.Title):
		return "title"
	case len(m.Choices) > MaxChoices:
		return "choices"
	case m.Key != "" && !key(m.Key):
		return "key"
	case m.Link != "" && !ValidLink(m.Link):
		return "link"
	}
	for i, c := range m.Choices {
		if !key(c.ID) || c.Label == "" || !messageText(c.Label) {
			return "choice"
		}
		if slices.ContainsFunc(m.Choices[:i], func(o Choice) bool { return o.ID == c.ID }) {
			return "choice"
		}
	}
	return ""
}

// messageText reports whether s is valid UTF-8 of at most MaxMessageText runes.
func messageText(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= MaxMessageText
}

// key reports whether s is 1 to MaxKeyLength letters, digits or _ of ASCII.
func key(s string) bool {
	if s == "" || len(s) > MaxKeyLength {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// ValidLink admits an https address with a host and without user information, or an
// absolute path of the platform's own interface (not "//", which is another host), both
// within MaxLinkLength and without spaces, backslashes, control characters (C0, DEL and
// C1) or the line and paragraph separators U+2028 and U+2029: a tap must not open another
// app or a scheme the device would hand to the system.
func ValidLink(link string) bool {
	if link == "" || len(link) > MaxLinkLength || strings.IndexFunc(link, forbiddenInLink) >= 0 {
		return false
	}
	if strings.HasPrefix(link, "/") {
		return !strings.HasPrefix(link, "//")
	}
	u, err := url.Parse(link)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

func forbiddenInLink(r rune) bool {
	return r == ' ' || r == '\\' || unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}
