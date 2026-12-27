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
