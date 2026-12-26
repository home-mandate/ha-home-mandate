// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"log/slog"
	"slices"
	"sync"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
)

// maxRangeWarned bounds the devices rangeWarnings remembers; past it, it forgets them all
// and at worst logs a reading once more.
const maxRangeWarned = 1024

// rangeWarnings logs a reading that read shows as null because it is outside the range of
// its unit (rangeFault): a fault of the adapter or the device that the household should
// see, once per device and reading until the value is in range again, not on every read.
type rangeWarnings struct {
	mu     sync.Mutex
	warned map[string][]string // entity ID => the readings logged as out of range
}

// note logs the faults of the device entityID that were not logged before, and remembers
// them as its faults now.
func (w *rangeWarnings) note(log *slog.Logger, entityID string, faults []rangeFault) {
	w.mu.Lock()
	before, now := w.warned[entityID], make([]string, 0, len(faults))
	var fresh []rangeFault
	for _, f := range faults {
		now = append(now, f.reading)
		if !slices.Contains(before, f.reading) {
			fresh = append(fresh, f)
		}
	}
	switch {
	case len(now) == 0:
		delete(w.warned, entityID)
	case before == nil && len(w.warned) >= maxRangeWarned, w.warned == nil:
		w.warned = map[string][]string{entityID: now}
	default:
		w.warned[entityID] = now
	}
	w.mu.Unlock()
	for _, f := range fresh {
		log.Warn("a reading outside the range of its unit, read shows it as null", "entity_id", entityID, "reading", f.reading,
			"value", f.value)
	}
}

// readDevice is readView of dev, logging the readings it shows as null for being out of
// range (rangeWarnings).
func (g *Gateway) readDevice(dev catalog.Device) (string, map[string]any) {
	state, attrs, faults := readViewFaults(dev)
	g.ranges.note(g.cfg.Logger, dev.EntityID, faults)
	return state, attrs
}
