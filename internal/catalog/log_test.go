// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The ID of a resource that is left out is whatever the adapter sent: the log shows its
// harmless beginning, the adapter gets the ID back as it sent it.
func TestTheLogShowsNoRawIDs(t *testing.T) {
	c, h := hostCatalog(t)
	var buf bytes.Buffer
	c.log = slog.New(slog.NewJSONHandler(&buf, nil)) // JSON leaves format characters as they are
	hostile := "light.\u202eneddih\u200b\x1b[2J" + strings.Repeat("x", 2*maxLoggedID)
	s := hostHouse()
	s.Resources = append(s.Resources, platform.Resource{ID: hostile, Identity: "hostile", Category: "light"})
	ack := h.Directory(s)
	if len(ack.Rejected) != 1 || ack.Rejected[0].ID != hostile {
		t.Errorf("rejected %+v, want the ID as sent", ack.Rejected)
	}
	log := buf.String()
	if !strings.Contains(log, `"id":"light.neddih`) {
		t.Errorf("the log does not name the resource: %s", log)
	}
	for _, raw := range []string{"\u202e", `\u202e`, "\u200b", `\u200b`, "\x1b", `\u001b`, strings.Repeat("x", maxLoggedID)} {
		if strings.Contains(log, raw) {
			t.Errorf("the log has %q: %s", raw, log)
		}
	}
}
