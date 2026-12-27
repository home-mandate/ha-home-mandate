// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// FuzzDecodeNotified: the journal's notified column of any content, in the old form, the
// new one or neither. decodeNotified never panics; a device of the old form is a push
// channel of the legacy adapter with the service as address; what it returns, written
// again as the journal writes it, reads back the same and without error.
func FuzzDecodeNotified(f *testing.F) {
	for _, s := range []string{
		`[{"user_id":"u1","service":"mobile_app_markus","lang":"de"}]`,
		`[{"user_id":"u1","adapter":"hass","kind":"push","address":"mobile_app_markus","lang":"en"}]`,
		`[{"user_id":"u1","service":"mobile_app_markus","address":"x"}]`,
		`[{"user_id":7}]`, `null`, `[]`, `{}`, `[{`, `[null]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeNotified(data)
		var stored []storedNotified
		if json.Unmarshal(data, &stored) == nil && err == nil {
			if len(got) != len(stored) {
				t.Fatalf("%d devices read of %d without an error", len(got), len(stored))
			}
			for i, d := range stored {
				if d.Adapter == "" && d.Kind == "" && d.Address == "" &&
					got[i].Channel != (platform.Channel{Adapter: LegacyAdapter, Kind: platform.ChannelPush, Address: d.Service}) {
					t.Fatalf("old form %+v read as %+v", d, got[i])
				}
			}
		}
		again, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodeNotified(again)
		if err != nil || !slices.Equal(back, got) {
			t.Fatalf("round trip of %s: %+v, %v; want %+v", again, back, err, got)
		}
	})
}
