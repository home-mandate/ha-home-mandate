// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestValidSubject(t *testing.T) {
	for s, want := range map[string]bool{
		"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c":      true, // Home Assistant's form
		"local-admin":                           true,
		"u_1":                                   true,
		"A-Z_a-z_0-9":                           true,
		strings.Repeat("s", MaxSubjectLength):   true,
		strings.Repeat("s", MaxSubjectLength+1): false,
		"":                                      false,
		"an na":                                 false,
		"user.1":                                false,
		"user/1":                                false,
		"user@home":                             false,
		"üser":                                  false,
		"user\n":                                false,
		"user\x00":                              false,
		"-":                                     true,
		"user+admin":                            false,
		"user1\u200b":                           false,
	} {
		if got := ValidSubject(s); got != want {
			t.Errorf("ValidSubject(%q) = %v, want %v", s, got, want)
		}
	}
}

// person is a valid person: an administrator.
func person() Person {
	return Person{Subject: "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c", Name: "Markus", Admin: true, Active: true}
}

func TestCheckPerson(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(p *Person)
		field  string // empty: valid
	}{
		{"valid", func(*Person) {}, ""},
		{"no administrator", func(p *Person) { p.Admin = false }, ""},
		{"inactive", func(p *Person) { p.Admin, p.Active = false, false }, ""},
		{"a system account that administers", func(p *Person) { p.System = true }, ""},
		{"without a name", func(p *Person) { p.Name = "" }, ""},
		{"name of the longest length", func(p *Person) { p.Name = strings.Repeat("n", MaxNameBytes) }, ""},
		{"subject of the longest length", func(p *Person) { p.Subject = strings.Repeat("s", MaxSubjectLength) }, ""},
		{"no subject", func(p *Person) { p.Subject = "" }, "subject"},
		{"subject one too long", func(p *Person) { p.Subject = strings.Repeat("s", MaxSubjectLength+1) }, "subject"},
		{"subject with a space", func(p *Person) { p.Subject = "an na" }, "subject"},
		{"name one too long", func(p *Person) { p.Name = strings.Repeat("n", MaxNameBytes+1) }, "name"},
		{"name not UTF-8", func(p *Person) { p.Name = "Markus \xff" }, "name"},
		{"an inactive administrator", func(p *Person) { p.Active = false }, "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := person()
			tc.change(&p)
			err := CheckPerson(p)
			if tc.field == "" {
				if err != nil {
					t.Errorf("CheckPerson(%+v) = %v, want valid", p, err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidPerson) || !strings.HasSuffix(err.Error(), ": "+tc.field) {
				t.Errorf("CheckPerson = %v, want ErrInvalidPerson of %s", err, tc.field)
			}
		})
	}
}

// member is a valid person of the household with two devices.
func member() HouseholdPerson {
	return HouseholdPerson{Subject: "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c", Name: "Markus M.",
		Devices: []string{"device_tracker.iphone_markus", "device_tracker.mac"}}
}

func TestCheckHouseholdPerson(t *testing.T) {
	devices := make([]string, MaxPersonDevices)
	for i := range devices {
		devices[i] = fmt.Sprintf("d%d", i)
	}
	for _, tc := range []struct {
		name   string
		change func(h *HouseholdPerson)
		field  string
	}{
		{"valid", func(*HouseholdPerson) {}, ""},
		{"without a name", func(h *HouseholdPerson) { h.Name = "" }, ""},
		{"without devices", func(h *HouseholdPerson) { h.Devices = nil }, ""},
		{"the most devices", func(h *HouseholdPerson) { h.Devices = devices }, ""},
		{"device of the longest length", func(h *HouseholdPerson) { h.Devices = []string{strings.Repeat("d", MaxIDLength)} }, ""},
		{"no subject", func(h *HouseholdPerson) { h.Subject = "" }, "subject"},
		{"subject one too long", func(h *HouseholdPerson) { h.Subject = strings.Repeat("s", MaxSubjectLength+1) }, "subject"},
		{"name one too long", func(h *HouseholdPerson) { h.Name = strings.Repeat("n", MaxNameBytes+1) }, "name"},
		{"name not UTF-8", func(h *HouseholdPerson) { h.Name = "\xff" }, "name"},
		{"one device too many", func(h *HouseholdPerson) { h.Devices = append(devices, "one more") }, "devices"},
		{"an empty device", func(h *HouseholdPerson) { h.Devices = []string{""} }, "devices"},
		{"a device with a space", func(h *HouseholdPerson) { h.Devices = []string{"device tracker"} }, "devices"},
		{"a device one too long", func(h *HouseholdPerson) { h.Devices = []string{strings.Repeat("d", MaxIDLength+1)} }, "devices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := member()
			tc.change(&h)
			err := CheckHouseholdPerson(h)
			if tc.field == "" {
				if err != nil {
					t.Errorf("CheckHouseholdPerson(%+v) = %v, want valid", h, err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidPerson) || !strings.HasSuffix(err.Error(), ": "+tc.field) {
				t.Errorf("CheckHouseholdPerson = %v, want ErrInvalidPerson of %s", err, tc.field)
			}
		})
	}
}

// The people's types are plain data under the same JSON names in every adapter.
func TestPersonJSON(t *testing.T) {
	data, err := json.Marshal([]any{person(), member()})
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"subject":"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c","name":"Markus","admin":true,"active":true,"system":false},` +
		`{"subject":"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c","name":"Markus M.","devices":["device_tracker.iphone_markus","device_tracker.mac"]}]`
	if string(data) != want {
		t.Errorf("JSON\n%s\nwant\n%s", data, want)
	}
}

// A secret never shows its value: not formatted, logged or encoded.
func TestSecretRedacts(t *testing.T) {
	const value = "eyJhbGciOiJIUzI1NiJ9.secret-value"
	s := Secret(value)
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "token", s)
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "token", s)
	encoded, err := json.Marshal(struct{ Token Secret }{s})
	if err != nil {
		t.Fatal(err)
	}
	out := fmt.Sprintf("%v %+v %#v %s %q %v", s, s, s, s, s, s.LogValue()) + log.String() + string(encoded)
	if strings.Contains(out, "secret-value") {
		t.Errorf("value shown: %s", out)
	}
	if got := fmt.Sprintf("%#v", s); got != `platform.Secret("[redacted]")` {
		t.Errorf("%%#v = %s", got)
	}
	if s.String() != "[redacted]" || string(encoded) != `{"Token":"[redacted]"}` {
		t.Errorf("String %q, JSON %s", s.String(), encoded)
	}
	if string(s) != value {
		t.Error("the value itself changed")
	}
}
