// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// AdapterName is the adapter of Home Assistant in the channels and answers of the
// notification contract (platform.Channel, platform.Answer).
const AdapterName = "hass"

// Push delivers the core's messages to the Companion App on people's phones. It
// implements platform.Notifier: the channel's address is the notify service of the device
// (mobile_app_…), a choice becomes an actionable button that requires unlocking the
// phone, the key the notification's tag. Before every message and every clearing it
// checks the device registry again (phonebook.go): it sends only to a channel bound to its
// phone that still has exactly the stored service, and nothing while the registry cannot
// be read. A phone whose service changes is not trusted until an administrator chooses it
// again.
type Push struct{ c *Client }

var _ platform.Notifier = Push{}

// Push returns the push notifications of c.
func (c *Client) Push() Push { return Push{c: c} }

// Send sends m to the device of ch through notify.<address>.
func (p Push) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if err := ours(ch); err != nil {
		return err
	}
	if err := platform.CheckMessage(m); err != nil {
		return fmt.Errorf("%w: %w", ErrCommandNotAllowed, err)
	}
	service, err := p.service(ctx, ch)
	if err != nil {
		return err
	}
	return p.c.sendNotification(ctx, service, NotificationOf(m))
}

// Clear removes the message with key from the device of ch.
func (p Push) Clear(ctx context.Context, ch platform.Channel, key string) error {
	if err := ours(ch); err != nil {
		return err
	}
	service, err := p.service(ctx, ch)
	if err != nil {
		return err
	}
	return p.c.removeNotification(ctx, service, key)
}

// service is the address of ch if it is bound and reaches exactly its phone now; else an
// error wrapping platform.ErrUnreachableChannel, platform.ErrUncheckedChannel if Home
// Assistant could not tell. Each refusal is logged with its reason,
// the binding and the registry ID of a phone in the way, never with a name.
func (p Push) service(ctx context.Context, ch platform.Channel) (string, error) {
	if ch.Binding == "" {
		p.c.log.Warn("nothing sent to the phone: no device chosen for it", "notify_service", ch.Address, "reason", "unbound")
		return "", fmt.Errorf("%w: unbound", platform.ErrUnreachableChannel)
	}
	view, err := p.c.phones.current(ctx)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) { // else the caller went away, or the gateway stops
			p.c.log.Warn("nothing sent to the phone: the device registry cannot be read", "notify_service", ch.Address, "error", err)
		}
		return "", fmt.Errorf("%w: the device registry cannot be read: %w", platform.ErrUncheckedChannel, err)
	}
	st := view.status(ch)
	if st.State != platform.ChannelOK {
		p.c.log.Warn("nothing sent to the phone: it is not certain to reach it", "notify_service", ch.Address,
			"reason", string(st.State), "binding", ch.Binding, "blocked_by", st.BlockedBy)
		refusal := platform.ErrUnreachableChannel
		if st.State == platform.ChannelUnknown {
			refusal = platform.ErrUncheckedChannel
		}
		return "", fmt.Errorf("%w: %s", refusal, st.State)
	}
	return ch.Address, nil
}

// ours refuses a channel that is not a valid push channel of this adapter (CheckChannel).
func ours(ch platform.Channel) error {
	if err := CheckChannel(ch); err != nil {
		return fmt.Errorf("%w: %w", ErrCommandNotAllowed, err)
	}
	return nil
}

// NotificationOf is m as the Companion App shows it: the body as its message, each choice
// a button, the key as its tag and the link as what a tap opens.
func NotificationOf(m platform.Message) Notification {
	n := Notification{Title: m.Title, Message: m.Body, Tag: m.Key, URL: m.Link, Sticky: m.Sticky}
	if len(m.Choices) > 0 {
		n.Actions = make([]NotificationAction, len(m.Choices))
		for i, c := range m.Choices {
			n.Actions[i] = NotificationAction{Action: c.ID, Title: c.Label, Destructive: c.Destructive}
		}
	}
	return n
}

// ReadAnswer reads a mobile_app_notification_action event: the button pressed (data.action)
// and the user whose device pressed it (context.user_id, which Home Assistant sets from the
// app's token; empty if it did not). It reports false for data json.Unmarshal refuses into
// a struct (`null` gives true with empty fields).
// Both stay as Home Assistant sent them; the core decides what counts.
func ReadAnswer(e Event) (platform.Answer, bool) {
	var data struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return platform.Answer{}, false
	}
	return platform.Answer{Adapter: AdapterName, User: e.Context.UserID, Choice: data.Action}, true
}

// ReadDismissal reads a mobile_app_notification_cleared event (Android): the tag of the
// notification removed (data.tag) and the user of the device. It reports false for data
// json.Unmarshal refuses into a struct (`null` gives true with empty fields).
func ReadDismissal(e Event) (platform.Dismissal, bool) {
	var data struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return platform.Dismissal{}, false
	}
	return platform.Dismissal{Adapter: AdapterName, User: e.Context.UserID, Key: data.Tag}, true
}

// Answers returns the handler of mobile_app_notification_action events that reports each
// answer to inbox. It runs on the client's read loop, as inbox must allow.
func Answers(inbox platform.Inbox) func(Event) {
	return func(e Event) {
		if a, ok := ReadAnswer(e); ok {
			inbox.Answered(a)
		}
	}
}

// Dismissals returns the handler of mobile_app_notification_cleared events that reports
// each dismissal to inbox. It runs on the client's read loop, as inbox must allow.
func Dismissals(inbox platform.Inbox) func(Event) {
	return func(e Event) {
		if d, ok := ReadDismissal(e); ok {
			inbox.Dismissed(d)
		}
	}
}
