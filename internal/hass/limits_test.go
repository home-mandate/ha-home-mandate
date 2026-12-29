// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Texts, actions and tap targets are accepted up to their limit, counted in characters (runes)
// where the limit is one of text; one more is refused (TestNotifyRejects, TestBellRefuses…).
func TestNotificationsUpToTheirLimits(t *testing.T) {
	f := newFakeHA(t)
	got := make(chan fakeMsg, 2)
	f.handle("call_service", func(m fakeMsg) (any, *CommandError) {
		got <- m
		return map[string]any{}, nil
	})
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	longest := strings.Repeat("ä", maxNotifyText) // two bytes each: the limit is in characters
	if err := c.Bell().Ring(context.Background(), testBellID, platform.Message{Title: longest, Body: longest}); err != nil {
		t.Fatalf("bell with title and message of %d characters: %v", maxNotifyText, err)
	}
	<-got
	n := Notification{Title: "t", Message: "m", Actions: []NotificationAction{{Action: "HM_APPROVE_x", Title: longest}}}
	if err := c.sendNotification(context.Background(), "mobile_app_pixel_9", n); err != nil {
		t.Fatalf("action title of %d characters: %v", maxNotifyText, err)
	}
	<-got
}

func TestValidTapTargetUpToItsLimit(t *testing.T) {
	base := "https://hm.example.org/ui/#/"
	exact := base + strings.Repeat("a", maxNotifyURL-len(base))
	if !ValidTapTarget(exact) {
		t.Errorf("a target of %d bytes is refused", maxNotifyURL)
	}
	if ValidTapTarget(exact + "a") {
		t.Errorf("a target of %d bytes is accepted", maxNotifyURL+1)
	}
}

// The smallest durations keep jitter within [d/2, d] as well; they leave no room to draw from.
func TestJitterOfTheSmallestDurations(t *testing.T) {
	for _, d := range []time.Duration{1, 2, 3} {
		for range 50 {
			if j := jitter(d); j < d/2 || j > d {
				t.Fatalf("jitter(%v) = %v, want within [%v, %v]", d, j, d/2, d)
			}
		}
	}
}

// A failed answer without an error object is still a failure.
func TestDecodeUserOfAFailureWithoutError(t *testing.T) {
	_, err := decodeUser(message{Success: false})
	if err == nil || !strings.Contains(err.Error(), "current user") {
		t.Fatalf("decodeUser of a failure without error = %v, want an error about the current user", err)
	}
}
