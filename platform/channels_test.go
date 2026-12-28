// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"strings"
	"testing"
)

// candidate is a valid candidate: a phone with an owner.
func candidate() ChannelCandidate {
	return ChannelCandidate{Channel: push(), Name: "Pixel 9 von Anna", SuggestCritical: false, Owner: "1a2b3c4d5e6f708192a3b4c5d6e7f809"}
}

func TestCheckCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(c *ChannelCandidate)
		valid  bool
	}{
		{"valid", func(*ChannelCandidate) {}, true},
		{"without an owner", func(c *ChannelCandidate) { c.Owner = "" }, true},
		{"critical suggested", func(c *ChannelCandidate) { c.SuggestCritical = true }, true},
		{"name of the longest length", func(c *ChannelCandidate) { c.Name = strings.Repeat("n", MaxNameBytes) }, true},
		{"invalid channel", func(c *ChannelCandidate) { c.Channel.Kind = "mail" }, false},
		{"no name", func(c *ChannelCandidate) { c.Name = "" }, false},
		{"name one too long", func(c *ChannelCandidate) { c.Name = strings.Repeat("n", MaxNameBytes+1) }, false},
		{"name not UTF-8", func(c *ChannelCandidate) { c.Name = "Pixel \xff" }, false},
		{"owner with a space", func(c *ChannelCandidate) { c.Owner = "an na" }, false},
		{"owner one too long", func(c *ChannelCandidate) { c.Owner = strings.Repeat("o", MaxIDLength+1) }, false},
		{"state ok", func(c *ChannelCandidate) { c.State = ChannelOK }, true},
		{"ambiguous", func(c *ChannelCandidate) { c.State, c.Owner = ChannelAmbiguous, "" }, true},
		{"no device", func(c *ChannelCandidate) { c.State, c.Owner = ChannelNoDevice, "" }, true},
		{"unsupported", func(c *ChannelCandidate) { c.State, c.Owner = ChannelUnsupported, "" }, true},
		{"missing is no candidate's", func(c *ChannelCandidate) { c.State = ChannelMissing }, false},
		{"unknown state", func(c *ChannelCandidate) { c.State = "gone" }, false},
		{"owner of an ambiguous one", func(c *ChannelCandidate) { c.State = ChannelAmbiguous }, false},
		{"critical for an ambiguous one", func(c *ChannelCandidate) { c.State, c.Owner, c.SuggestCritical = ChannelAmbiguous, "", true }, false},
		{"bound but ambiguous", func(c *ChannelCandidate) { c.State, c.Owner, c.Channel.Binding = ChannelAmbiguous, "", "dev1" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := candidate()
			tc.change(&c)
			err := CheckCandidate(c)
			if (err == nil) != tc.valid || err != nil && !errors.Is(err, ErrInvalidChannel) {
				t.Errorf("CheckCandidate(%+v) = %v, want valid %v", c, err, tc.valid)
			}
		})
	}
}

// Every state is one of the list; a candidate counts as one to choose only when ok.
func TestChannelStates(t *testing.T) {
	for _, s := range []ChannelState{ChannelOK, ChannelMissing, ChannelAmbiguous, ChannelNoDevice, ChannelUnsupported, ChannelUnknown} {
		if !s.Valid() {
			t.Errorf("%q not valid", s)
		}
	}
	if ChannelState("").Valid() || ChannelState("gone").Valid() {
		t.Error("an empty or unknown state is valid")
	}
	if !(ChannelCandidate{}).Choosable() || !(ChannelCandidate{State: ChannelOK}).Choosable() || (ChannelCandidate{State: ChannelAmbiguous}).Choosable() {
		t.Error("Choosable")
	}
}
