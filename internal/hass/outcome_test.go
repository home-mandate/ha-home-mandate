// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A command that went out, or may have, and whose answer never came is
// ErrOutcomeUnknown: Home Assistant may have carried it out. It keeps what the error
// satisfied before, so callers that test for ErrDisconnected or the context's error see
// no change. A command that was never written is no ErrOutcomeUnknown.

var lightOn = ServiceCall{Domain: "light", Service: "turn_on", EntityID: "light.kitchen"}

// heldCallService makes Home Assistant take every call_service and never answer until the
// test ends; got receives each call when it arrived.
func heldCallService(t *testing.T, f *fakeHA) (got <-chan struct{}) {
	t.Helper()
	ch, release := make(chan struct{}, 8), make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.handle("call_service", func(fakeMsg) (any, *CommandError) {
		ch <- struct{}{}
		<-release
		return nil, nil
	})
	return ch
}

func TestAnAnswerLostToADisconnectIsOutcomeUnknown(t *testing.T) {
	f := newFakeHA(t)
	got := heldCallService(t, f)
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)

	errc := make(chan error, 1)
	go func() { errc <- c.CallService(context.Background(), lightOn) }()
	eventually(t, "call_service at HA", func() bool { return len(got) == 1 })
	f.dropAll()

	select {
	case err := <-errc:
		if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrDisconnected) {
			t.Errorf("CallService = %v, want ErrOutcomeUnknown and ErrDisconnected", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not fail after the connection was lost")
	}
}

func TestAnAnswerLostToTheContextIsOutcomeUnknown(t *testing.T) {
	for name, cause := range map[string]error{"deadline": context.DeadlineExceeded, "cancelled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHA(t)
			got := heldCallService(t, f)
			c, _ := startClient(t, testConfig(f.url()))
			waitReady(t, c)

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if cause == context.DeadlineExceeded {
				ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
			}
			defer cancel()
			if cause == context.Canceled {
				go func() {
					<-got
					cancel()
				}()
			}
			err := c.CallService(ctx, lightOn)
			if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, cause) {
				t.Errorf("CallService = %v, want ErrOutcomeUnknown and %v", err, cause)
			}
			if errors.Is(err, ErrDisconnected) {
				t.Errorf("CallService = %v: the connection is not lost", err)
			}
			if n := f.count("call_service"); n != 1 {
				t.Errorf("call_service reached HA %d times, want 1", n)
			}
		})
	}
}

// A write that fails may have put part of the frame on the wire.
func TestAFailedWriteIsOutcomeUnknown(t *testing.T) {
	f := newFakeHA(t)
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)

	// Closed after the request is registered and right before it is written.
	_, err := c.send(context.Background(), command{Type: "get_config"}, func(int64, uint64) bool {
		_ = c.conn.CloseNow()
		return true
	})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrDisconnected) {
		t.Errorf("send = %v, want ErrOutcomeUnknown and ErrDisconnected", err)
	}
}

// What fails before the write was not sent: no ErrOutcomeUnknown.
func TestACommandNotWrittenIsNoOutcomeUnknown(t *testing.T) {
	t.Run("no connection", func(t *testing.T) {
		c, err := New(testConfig("ws://localhost:1/api/websocket"))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.CallService(context.Background(), lightOn); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("CallService before Run = %v, want ErrDisconnected only", err)
		}
	})
	t.Run("connection replaced", func(t *testing.T) {
		f := newFakeHA(t)
		c, _ := startClient(t, testConfig(f.url()))
		waitReady(t, c)
		c.mu.Lock()
		oldGen := c.gen
		c.mu.Unlock()
		f.dropAll()
		f.waitAuthenticated(2)
		waitReady(t, c)
		if _, _, err := c.write(context.Background(), oldGen, command{Type: "get_config"}, nil); !errors.Is(err, ErrDisconnected) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("write with old generation = %v, want ErrDisconnected only", err)
		}
	})
	t.Run("waiting for the writer", func(t *testing.T) {
		f := newFakeHA(t)
		c, _ := startClient(t, testConfig(f.url()))
		waitReady(t, c)
		c.writeSem <- struct{}{}
		defer func() { <-c.writeSem }()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := c.CallService(ctx, lightOn); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("CallService = %v, want DeadlineExceeded only", err)
		}
	})
	t.Run("context ended before the write", func(t *testing.T) {
		f := newFakeHA(t)
		c, _ := startClient(t, testConfig(f.url()))
		waitReady(t, c)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.CallService(ctx, lightOn); !errors.Is(err, context.Canceled) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("CallService = %v, want Canceled only", err)
		}
		roundTrip(t, c)
		if n := f.count("call_service"); n != 0 {
			t.Errorf("call_service reached HA %d times", n)
		}
	})
	t.Run("refused by the allowlist", func(t *testing.T) {
		f := newFakeHA(t)
		c, _ := startClient(t, testConfig(f.url()))
		waitReady(t, c)
		err := c.CallService(context.Background(), ServiceCall{Domain: "homeassistant", Service: "restart", EntityID: "homeassistant.x"})
		if errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("CallService = %v", err)
		}
	})
}
