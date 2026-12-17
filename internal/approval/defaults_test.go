// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Waits not configured (zero or less) take their defaults; configured ones stay.
func TestNewFillsInTheDefaultWaits(t *testing.T) {
	for _, unset := range []time.Duration{0, -time.Second} {
		s := New(Config{ResendDelay: unset, ReconnectRetry: unset, MaxTimeout: unset})
		if s.cfg.ResendDelay != resendDelay || s.cfg.ReconnectRetry != reconnectRetry || s.cfg.MaxTimeout != defaultMaxTimeout {
			t.Errorf("%v: config = %+v", unset, s.cfg)
		}
	}
	s := New(Config{ResendDelay: time.Second, ReconnectRetry: 2 * time.Second, MaxTimeout: 3 * time.Second})
	if s.cfg.ResendDelay != time.Second || s.cfg.ReconnectRetry != 2*time.Second || s.cfg.MaxTimeout != 3*time.Second {
		t.Errorf("configured = %+v", s.cfg)
	}
}

// A request without a timeout of its own waits for the upper limit, as one beyond it does.
func TestARequestTimeoutIsBoundedByTheLimit(t *testing.T) {
	s := New(Config{MaxTimeout: time.Minute})
	for given, want := range map[time.Duration]time.Duration{0: time.Minute, -time.Second: time.Minute, 30 * time.Second: 30 * time.Second,
		2 * time.Minute: time.Minute} {
		if got := s.timeout(Request{Timeout: given}); got != want {
			t.Errorf("timeout(%v) = %v, want %v", given, got, want)
		}
	}
}

// shownID removes schemes of up to 32 characters, also an empty one, and keeps at most
// maxID characters.
func TestShownIDBounds(t *testing.T) {
	scheme := strings.Repeat("s", maxSchemeLength)
	for in, want := range map[string]string{
		"://agent":                   "agent",
		scheme + "://agent":          "agent",
		scheme + "x://agent":         scheme + "x://agent",
		strings.Repeat("a", maxID+5): strings.Repeat("a", maxID),
	} {
		if got := shownID(in); got != want {
			t.Errorf("shownID(%q) = %q, want %q", in, got, want)
		}
	}
}

// Open lists the requests in the order they were asked.
func TestOpenListsRequestsInTheOrderAsked(t *testing.T) {
	e := newEnv(t, time.Minute)
	var ids []string
	for _, device := range []string{"Front door", "Back door", "Garden gate"} {
		req := request()
		req.Device, req.ClientID = device, "hm-client:"+strings.ReplaceAll(strings.ToLower(device), " ", "-")
		p, err := e.svc.Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	open := e.svc.Open()
	if len(open) != len(ids) {
		t.Fatalf("open = %+v", open)
	}
	for i, o := range open {
		if o.ID != ids[i] {
			t.Errorf("open[%d] = %s, want %s", i, o.ID, ids[i])
		}
	}
}
