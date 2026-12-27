// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// FuzzDecodeNotified: the journal's notified column of any content, in the old form, the
// new one or neither. decodeNotified never panics; a device of the old form (a service and
// nothing of a channel) is a push channel of the legacy adapter with the service as
// address; a device it returns otherwise is one platform.CheckChannel admits; a device of
// neither form is reported; what it returns, written again as the journal writes it,
// reads back the same, and without error where every address passes CheckChannel.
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
		if json.Unmarshal(data, &stored) == nil {
			kept := 0
			for _, d := range stored {
				old := d.Service != "" && d.Adapter == "" && d.Kind == "" && d.Address == ""
				neu := d.Service == "" && platform.CheckChannel(platform.Channel{Adapter: d.Adapter, Kind: d.Kind, Address: d.Address}) == nil
				if !old && !neu {
					continue
				}
				if want := (platform.Channel{Adapter: LegacyAdapter, Kind: platform.ChannelPush, Address: d.Service}); old && got[kept].Channel != want {
					t.Fatalf("old form %+v read as %+v", d, got[kept])
				}
				kept++
			}
			if kept != len(got) || (kept != len(stored)) != (err != nil) {
				t.Fatalf("%d of %d devices read, %d of a form, error %v", len(got), len(stored), kept, err)
			}
		}
		again, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		// Old devices whose service the contract refuses are left out when read again.
		valid := slices.DeleteFunc(slices.Clone(got), func(n Notified) bool { return platform.CheckChannel(n.Channel) != nil })
		back, err := decodeNotified(again)
		if !slices.Equal(back, valid) || (err != nil) != (len(valid) != len(got)) {
			t.Fatalf("round trip of %s: %+v, %v; want %+v", again, back, err, valid)
		}
	})
}
