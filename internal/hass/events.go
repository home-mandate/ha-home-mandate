// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"
)

// subscribeLimit bounds how long resubscribe waits for Home Assistant to confirm one
// subscription: one it never answers, while it answers pings, would otherwise hold the
// connection without the events (and OnConnect) for good.
const subscribeLimit = 10 * time.Second

// subscribeTimeout is subscribeLimit, a variable for tests.
var subscribeTimeout = subscribeLimit

// Need says whether the client can follow Home Assistant without a subscription.
type Need int

const (
	// Required subscriptions keep the client current, e.g. the catalog's state_changed.
	// If HA refuses one after a reconnect, or does not confirm it within subscribeTimeout,
	// the connection ends without OnConnect and Run reconnects.
	Required Need = iota
	// Optional subscriptions serve a feature that may be missing, e.g. the mobile app
	// events a Home Assistant user without administrator rights may not subscribe to. If
	// HA refuses one after a reconnect, or does not confirm it within subscribeTimeout,
	// that is logged and the connection carries on; the next connection tries again.
	Optional
)

// Subscription is an event subscription. It survives reconnects.
type Subscription struct {
	c         *Client
	eventType string
	need      Need
	handler   func(Event)

	// guarded by c.mu: active on the connection with generation gen under id.
	gen uint64
	id  int64
	// regGen is the connection generation at registration. Subscriptions registered on
	// the current connection are activated by SubscribeEvents itself, older ones by
	// resubscribe, so that SubscribeEvents returns only after HA confirmed.
	regGen uint64
}

// SubscribeEvents subscribes to an allowlisted event type. need decides what a refusal
// after a reconnect does. handler runs on the read loop and must return quickly; it must
// not call the client synchronously. While disconnected, the subscription is registered
// and activated on the next connection. A refusal on the current connection is returned
// whatever need says.
func (c *Client) SubscribeEvents(ctx context.Context, eventType string, need Need, handler func(Event)) (*Subscription, error) {
	if handler == nil {
		return nil, errors.New("home assistant: nil event handler")
	}
	if err := checkAllowed(subscribeCommand(eventType)); err != nil {
		return nil, err
	}
	s := &Subscription{c: c, eventType: eventType, need: need, handler: handler}
	c.mu.Lock()
	s.regGen = c.gen
	c.subs[s] = struct{}{}
	c.mu.Unlock()

	err := c.activate(ctx, s)
	if err == nil || errors.Is(err, ErrDisconnected) {
		return s, nil
	}
	c.mu.Lock()
	delete(c.subs, s)
	c.mu.Unlock()
	return nil, err
}

// Active reports whether Home Assistant confirmed the subscription on the current
// connection. While one is being confirmed (Run, before OnConnect) it may be early.
func (s *Subscription) Active() bool {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.c.conn != nil && s.gen == s.c.gen
}

// Unsubscribe ends the subscription. It is safe to call more than once.
func (s *Subscription) Unsubscribe(ctx context.Context) error {
	c := s.c
	c.mu.Lock()
	_, registered := c.subs[s]
	delete(c.subs, s)
	active := registered && s.gen == c.gen && c.conn != nil
	id := s.id
	if active {
		delete(c.subByID, id)
	}
	s.gen = 0
	c.mu.Unlock()

	if !active {
		return nil
	}
	_, err := c.request(ctx, command{Type: "unsubscribe_events", Fields: map[string]any{"subscription": id}})
	if errors.Is(err, ErrDisconnected) {
		return nil
	}
	return err
}

func subscribeCommand(eventType string) command {
	return command{Type: "subscribe_events", Fields: map[string]any{"event_type": eventType}}
}

// activate subscribes s on the current connection unless it already is.
func (c *Client) activate(ctx context.Context, s *Subscription) error {
	var id int64
	_, err := c.send(ctx, subscribeCommand(s.eventType), func(newID int64, gen uint64) bool {
		if _, ok := c.subs[s]; !ok || s.gen == gen {
			return false
		}
		id, s.gen, s.id = newID, gen, newID
		c.subByID[newID] = s
		return true
	})
	if errors.Is(err, errSkipped) {
		return nil
	}
	if err != nil && id != 0 {
		c.mu.Lock()
		if s.id == id {
			delete(c.subByID, id)
			s.gen = 0
		}
		c.mu.Unlock()
		// Cancelled after the command was written: HA may hold the subscription.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			go c.unsubscribeID(id)
		}
	}
	return err
}

// unsubscribeID ends a subscription on HA on a best-effort basis.
func (c *Client) unsubscribeID(id int64) {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	_, _ = c.request(ctx, command{Type: "unsubscribe_events", Fields: map[string]any{"subscription": id}})
}

// resubscribe activates the subscriptions registered before the current connection. It
// stops at the first required one HA does not confirm, by a refusal or within
// subscribeTimeout, and returns its error; an optional one HA does not confirm is logged
// and skipped.
func (c *Client) resubscribe(ctx context.Context) error {
	c.mu.Lock()
	var subs []*Subscription
	for s := range maps.Keys(c.subs) {
		if s.regGen < c.gen {
			subs = append(subs, s)
		}
	}
	c.mu.Unlock()
	for _, s := range subs {
		err := c.activateWithin(ctx, s)
		switch {
		case err == nil:
		case s.need == Optional:
			if !errors.Is(err, ErrDisconnected) && ctx.Err() == nil {
				c.log.Error("home assistant subscription failed", "event_type", s.eventType, "error", err)
			}
		default:
			if ctx.Err() == nil {
				c.log.Error("home assistant subscription failed, reconnecting", "event_type", s.eventType, "error", err)
			}
			return fmt.Errorf("home assistant: subscribe %s: %w", s.eventType, err)
		}
	}
	return nil
}

// activateWithin is activate, bounded by subscribeTimeout. A subscription that times out
// after its command was written is ended on HA by activate.
func (c *Client) activateWithin(ctx context.Context, s *Subscription) error {
	ctx, cancel := context.WithTimeout(ctx, subscribeTimeout)
	defer cancel()
	return c.activate(ctx, s)
}
