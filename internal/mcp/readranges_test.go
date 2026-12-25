// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// A number that is no finite number, or that is one only before it is scaled, is outside
// every range: null, and a fault to log.
func TestWholeValueOfNoFiniteNumber(t *testing.T) {
	for _, n := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), math.MaxFloat64} {
		r := platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported}
		v, ok := wholeValue("setpoint", r, 100, -maxHundredths, maxHundredths)
		if f, isFault := v.(rangeFault); !ok || !isFault || f.reading != "setpoint" || !sameFloat(f.value, n) {
			t.Errorf("%v: %#v, %v; want a fault of setpoint", n, v, ok)
		}
	}
}

// sameFloat tells whether a and b are the same number, NaN the same as NaN.
func sameFloat(a, b float64) bool {
	return a == b || math.IsNaN(a) && math.IsNaN(b)
}

// The state of a climate device is a mode of set_mode, heat_cool as auto, or none: state
// and modes always agree.
func TestTheStateOfAClimateDeviceIsAModeOfTheVocabulary(t *testing.T) {
	for state, want := range map[string]string{"heat": "heat", "heat_cool": "auto", "auto": "auto", "off": "off", "dry": "dry",
		"fan_only": "fan_only", "eco": "", "boost": "", "unknown": "unknown", "unavailable": "unavailable"} {
		dev := deviceIn(haDevice{EntityID: "climate.x", Category: "climate", State: state, Attributes: map[string]any{
			"hvac_modes": []any{"off", "heat", "heat_cool", "auto", "dry", "fan_only", "eco"}}}, celsius)
		got, attrs := readView(dev)
		if got != want {
			t.Errorf("state %q: read %q, want %q", state, got, want)
		}
		modes, _ := attrs["modes"].([]any)
		if got != "" && got != agentUnknown && got != agentUnavailable && !containsAny(modes, got) {
			t.Errorf("state %q: read %q, not among the modes %v", state, got, modes)
		}
	}
}

func containsAny(list []any, v any) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// get_state shows a reading outside its range as null and logs it once, with the entity,
// the reading and the value, until it is in range again.
func TestAReadingOutOfRangeIsLoggedOnce(t *testing.T) {
	h := newHarness(t, readAll)
	var logs safeBuffer
	h.logger = slogText(&logs)
	h.url = h.serve(h.log)
	s := h.session()
	position := func(p float64) {
		h.catalog.put(haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": p}})
	}
	read := func() map[string]any {
		out, errText := h.call(s, "get_state", map[string]any{"entity_id": "cover.x"})
		if errText != "" {
			t.Fatal(errText)
		}
		attrs, _ := out["attributes"].(map[string]any)
		return attrs
	}
	warnings := func() int { return strings.Count(logs.String(), "outside the range") }
	position(150)
	for range 3 {
		if attrs := read(); attrs == nil || attrs["position"] != nil {
			t.Fatalf("attributes %v, want position null", attrs)
		} else if _, shown := attrs["position"]; !shown {
			t.Fatalf("attributes %v, want position null, not left out", attrs)
		}
	}
	if n := warnings(); n != 1 {
		t.Fatalf("%d warnings, want 1: %s", n, logs.String())
	}
	line := logs.String()
	for _, want := range []string{"level=WARN", "entity_id=cover.x", "reading=position", "value=150"} {
		if !strings.Contains(line, want) {
			t.Errorf("log %q lacks %s", line, want)
		}
	}
	position(50)
	if attrs := read(); attrs["position"] != float64(50) {
		t.Fatalf("attributes %v, want position 50", attrs)
	}
	position(-7)
	read()
	if n := warnings(); n != 2 {
		t.Errorf("%d warnings after the value was in range and left it again, want 2: %s", n, logs.String())
	}
}

// What rangeWarnings remembers is bounded: past maxRangeWarned devices it forgets them all,
// and at worst logs one of them again.
func TestRangeWarningsAreBounded(t *testing.T) {
	var logs safeBuffer
	log := slogText(&logs)
	var w rangeWarnings
	fault := []rangeFault{{reading: "position", value: 150}}
	for i := range maxRangeWarned + 10 {
		w.note(log, fmt.Sprintf("cover.c%d", i), fault)
		if n := len(w.warned); n > maxRangeWarned {
			t.Fatalf("%d remembered", n)
		}
	}
	if n := strings.Count(logs.String(), "outside the range"); n != maxRangeWarned+10 {
		t.Errorf("%d warnings, want one per device", n)
	}
	w.note(log, "cover.c0", fault)
	w.note(log, fmt.Sprintf("cover.c%d", maxRangeWarned+9), fault)
	if n := strings.Count(logs.String(), "outside the range"); n != maxRangeWarned+11 {
		t.Errorf("%d warnings, want one more for the device forgotten, none for the one remembered", n)
	}
	w.note(log, "cover.c0", nil)
	if _, kept := w.warned["cover.c0"]; kept {
		t.Error("a device in range again is still remembered")
	}
}

// A device with two readings out of range logs each once; one in range again is logged
// again only when it leaves the range anew, the other stays quiet.
func TestRangeWarningsPerReading(t *testing.T) {
	var logs safeBuffer
	log := slogText(&logs)
	var w rangeWarnings
	count := func() int { return strings.Count(logs.String(), "outside the range") }
	both := []rangeFault{{reading: "setpoint", value: 1e9}, {reading: "max_setpoint", value: -1e9}}
	w.note(log, "climate.x", both)
	w.note(log, "climate.x", both)
	if n := count(); n != 2 {
		t.Fatalf("%d warnings, want 2", n)
	}
	w.note(log, "climate.x", both[1:])
	w.note(log, "climate.x", both)
	if n := count(); n != 3 {
		t.Errorf("%d warnings, want 3", n)
	}
}

// slogText is a logger writing text lines to w.
func slogText(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, nil))
}
