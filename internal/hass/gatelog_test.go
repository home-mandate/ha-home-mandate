// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// take returns the lines logged since the last take.
func (b *lockedBuffer) take() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := strings.TrimSpace(b.buf.String())
	b.buf.Reset()
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// loggedDir is newDir with a log at Info into the returned buffer.
func loggedDir(t *testing.T, src DirectorySource) (*Directory, *recorder, *lockedBuffer) {
	t.Helper()
	logs := &lockedBuffer{}
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	d.Attach(r)
	d.Reconnected(context.Background(), true)
	<-d.refresh
	return d, r, logs
}

func refreshed(t *testing.T, d *Directory) {
	t.Helper()
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// gateHouse has a cover of each reason to be a gate besides a gate class, a garage door
// and a blind.
func gateHouse() *dirSource {
	src := classSource([]State{
		st("cover.garage", "closed", nil), st("cover.blind", "open", nil), st("cover.no_class", "open", nil),
		st("cover.odd", "open", nil), st("cover.yaml", "open", map[string]any{"device_class": "blind"}),
		st("light.a", "on", nil),
	}, map[string]RegistryClass{
		"cover.garage":   {EntityID: "cover.garage", OriginalDeviceClass: "garage"},
		"cover.blind":    {EntityID: "cover.blind", OriginalDeviceClass: "blind"},
		"cover.no_class": {EntityID: "cover.no_class"},
		"cover.odd":      {EntityID: "cover.odd", DeviceClass: "Blind\x1b[31m\n"},
	})
	return src
}

// The covers that are gates for another reason than a gate class are logged once, with
// their reasons and the class without control characters; the same set again logs
// nothing.
func TestCoversCountedAsGatesAreLogged(t *testing.T) {
	src := gateHouse()
	d, _, logs := loggedDir(t, src)
	refreshed(t, d)
	lines := logs.take()
	if len(lines) != 1 {
		t.Fatalf("logged %q, want one line", lines)
	}
	line := lines[0]
	for _, want := range []string{"level=INFO", `msg="covers counted as gates"`, "count=3", "cover.yaml=no_registry_entry",
		"cover.no_class=no_class", "cover.odd=unknown_class:Blind"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q lacks %q", line, want)
		}
	}
	if strings.ContainsAny(line, "\x1b") || strings.Contains(line, `\x1b`) || strings.Contains(line, `\n`) ||
		strings.Contains(line, "cover.garage") || strings.Contains(line, "cover.blind=") {
		t.Errorf("%q has control characters, the garage door or the blind", line)
	}
	refreshed(t, d)
	if lines := logs.take(); len(lines) != 0 {
		t.Errorf("the same set logged again: %q", lines)
	}
	// One fewer: logged again.
	src.set(func(f *dirSource) {
		f.classes["cover.no_class"] = RegistryClass{EntityID: "cover.no_class", DeviceClass: "shutter"}
	})
	refreshed(t, d)
	lines = logs.take()
	if !hasLine(lines, `msg="covers counted as gates"`, "count=2") || hasLine(lines, "cover.no_class=") {
		t.Errorf("after the change: %q", lines)
	}
}

// A house without such covers logs nothing, also not the first time.
func TestNoGatesWithoutAReasonLogNothing(t *testing.T) {
	src := classSource([]State{st("cover.garage", "closed", nil), st("cover.blind", "open", nil)}, map[string]RegistryClass{
		"cover.garage": {EntityID: "cover.garage", OriginalDeviceClass: "garage"},
		"cover.blind":  {EntityID: "cover.blind", OriginalDeviceClass: "blind"},
	})
	d, _, logs := loggedDir(t, src)
	refreshed(t, d)
	refreshed(t, d)
	if lines := logs.take(); len(lines) != 0 {
		t.Errorf("logged %q", lines)
	}
}

// At most maxLoggedGates covers are named; the count says how many there are.
func TestCoversCountedAsGatesAreBounded(t *testing.T) {
	var states []State
	for i := range maxLoggedGates + 5 {
		states = append(states, st(fmt.Sprintf("cover.c%02d", i), "open", nil))
	}
	d, _, logs := loggedDir(t, &dirSource{states: states})
	refreshed(t, d)
	lines := logs.take()
	if len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("count=%d", maxLoggedGates+5)) {
		t.Fatalf("logged %q", lines)
	}
	if got := strings.Count(lines[0], "=no_registry_entry"); got != maxLoggedGates {
		t.Errorf("%d covers named, want %d", got, maxLoggedGates)
	}
	if !strings.Contains(lines[0], "cover.c00=") || strings.Contains(lines[0], fmt.Sprintf("cover.c%02d=", maxLoggedGates)) {
		t.Errorf("not the first %d by ID: %q", maxLoggedGates, lines[0])
	}
}

// A cover whose category changes between two taken fetches is logged with both
// categories and its class; one that keeps its category is not.
func TestACoverCategoryChangeIsLogged(t *testing.T) {
	src := classSource([]State{st("cover.x", "open", nil), st("cover.y", "open", nil)}, map[string]RegistryClass{
		"cover.x": {EntityID: "cover.x", OriginalDeviceClass: "blind"},
		"cover.y": {EntityID: "cover.y", OriginalDeviceClass: "shutter"},
	})
	d, _, logs := loggedDir(t, src)
	refreshed(t, d)
	logs.take()
	src.set(func(f *dirSource) {
		f.classes["cover.x"] = RegistryClass{EntityID: "cover.x", DeviceClass: "garage", OriginalDeviceClass: "blind"}
		f.classes["cover.y"] = RegistryClass{EntityID: "cover.y", OriginalDeviceClass: "blind"}
	})
	refreshed(t, d)
	lines := logs.take()
	if len(lines) != 1 || !hasLine(lines, "level=INFO", `msg="cover category changed"`, "entity_id=cover.x", "from=cover", "to=gate", "class=garage") {
		t.Errorf("logged %q", lines)
	}
	src.set(func(f *dirSource) { f.classes["cover.x"] = RegistryClass{EntityID: "cover.x", DeviceClass: "door\x00"} })
	refreshed(t, d)
	// Still a gate: no category change, but a new reason.
	if lines := logs.take(); len(lines) != 1 || !hasLine(lines, `msg="covers counted as gates"`, "cover.x=unknown_class:door\uFFFD") {
		t.Errorf("an unknown class: %q", lines)
	}
}

// A fetch that fails logs no gates.
func TestAFailedFetchLogsNoGates(t *testing.T) {
	src := gateHouse()
	src.fail = "floors"
	d, _, logs := loggedDir(t, src)
	if err := d.Refresh(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if hasLine(logs.take(), "covers counted as gates") {
		t.Error("logged gates of a failed fetch")
	}
}

func TestLoggableClass(t *testing.T) {
	for in, want := range map[string]string{
		"blind": "blind", "Blind\x1b[0m": "Blind\uFFFD[0m", "a\u2028b": "a\uFFFDb", "\xff": "\uFFFD",
		strings.Repeat("x", maxLoggedClass+3): strings.Repeat("x", maxLoggedClass),
	} {
		if got := loggable(in); got != want {
			t.Errorf("loggable(%q) = %q, want %q", in, got, want)
		}
	}
	if got := loggable(strings.Repeat("x", maxLoggedClass-1) + "ü"); got != strings.Repeat("x", maxLoggedClass-1) {
		t.Errorf("cut inside a character: %q", got)
	}
}

// hasLine reports whether one of lines contains every part.
func hasLine(lines []string, parts ...string) bool {
	for _, l := range lines {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(l, p)
		}
		if ok {
			return true
		}
	}
	return false
}
