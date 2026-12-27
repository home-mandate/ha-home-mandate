// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// AdapterName is the adapter of Home Assistant in the channels and answers of the
// notification contract (platform.Channel, platform.Answer).
const AdapterName = "hass"

// Push delivers the core's messages to the Companion App on people's phones. It
// implements platform.Notifier: the channel's address is the notify service of the device
// (mobile_app_…), a choice becomes an actionable button that requires unlocking the
// phone, the key the notification's tag.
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
	return p.c.Notify(ctx, ch.Address, NotificationOf(m))
}

// Clear removes the message with key from the device of ch.
func (p Push) Clear(ctx context.Context, ch platform.Channel, key string) error {
	if err := ours(ch); err != nil {
		return err
	}
	return p.c.ClearNotification(ctx, ch.Address, key)
}

// ours refuses a channel that is not a valid push channel of this adapter.
func ours(ch platform.Channel) error {
	if err := platform.CheckChannel(ch); err != nil {
		return fmt.Errorf("%w: %w", ErrCommandNotAllowed, err)
	}
	if ch.Adapter != AdapterName || ch.Kind != platform.ChannelPush {
		return fmt.Errorf("%w: channel of adapter %q, kind %q", ErrCommandNotAllowed, ch.Adapter, ch.Kind)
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
