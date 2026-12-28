// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// push is a valid channel: a phone app reached through the adapter "hass".
func push() Channel {
	return Channel{Adapter: "hass", Kind: ChannelPush, Address: "mobile_app_pixel_9"}
}

// message returns a valid message with two choices, a key and a link.
func message() Message {
	return Message{Key: "hm_request_0123", Title: "Approval needed", Body: "Agent wants to unlock.\nExpand to answer.",
		Choices: []Choice{{ID: "HM_APPROVE_00ff", Label: "Allow"}, {ID: "HM_DENY_00ff", Label: "Deny", Destructive: true}},
		Link:    "https://ha.example.org/home_mandate/request/1", Sticky: true}
}

func TestCheckChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(c *Channel)
		valid  bool
	}{
		{"valid", func(*Channel) {}, true},
		{"no adapter", func(c *Channel) { c.Adapter = "" }, false},
		{"adapter of the longest length", func(c *Channel) { c.Adapter = strings.Repeat("a", MaxTermLength) }, true},
		{"adapter one too long", func(c *Channel) { c.Adapter = strings.Repeat("a", MaxTermLength+1) }, false},
		{"adapter with a space", func(c *Channel) { c.Adapter = "h a" }, false},
		{"no kind", func(c *Channel) { c.Kind = "" }, false},
		{"unknown kind", func(c *Channel) { c.Kind = "mail" }, false},
		{"no address", func(c *Channel) { c.Address = "" }, false},
		{"address of the longest length", func(c *Channel) { c.Address = strings.Repeat("m", MaxAddressLength) }, true},
		{"address one too long", func(c *Channel) { c.Address = strings.Repeat("m", MaxAddressLength+1) }, false},
		{"address with a newline", func(c *Channel) { c.Address = "mobile\napp" }, false},
		{"bound", func(c *Channel) { c.Binding = "0f1e2d3c4b5a69788796a5b4c3d2e1f0" }, true},
		{"binding of the longest length", func(c *Channel) { c.Binding = strings.Repeat("b", MaxAddressLength) }, true},
		{"binding one too long", func(c *Channel) { c.Binding = strings.Repeat("b", MaxAddressLength+1) }, false},
		{"binding with a space", func(c *Channel) { c.Binding = "dev 1" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := push()
			tc.change(&c)
			err := CheckChannel(c)
			if (err == nil) != tc.valid || err != nil && !errors.Is(err, ErrInvalidChannel) {
				t.Errorf("CheckChannel(%+v) = %v, want valid %v", c, err, tc.valid)
			}
		})
	}
}

func TestCheckMessage(t *testing.T) {
	long := strings.Repeat("ü", MaxMessageText)
	for _, tc := range []struct {
		name   string
		change func(m *Message)
		valid  bool
	}{
		{"valid", func(*Message) {}, true},
		{"only a body", func(m *Message) { *m = Message{Body: "x"} }, true},
		{"no body", func(m *Message) { m.Body = "" }, false},
		{"body of the longest length", func(m *Message) { m.Body = long }, true},
		{"body one too long", func(m *Message) { m.Body = long + "a" }, false},
		{"body not UTF-8", func(m *Message) { m.Body = "a\xff" }, false},
		{"title of the longest length", func(m *Message) { m.Title = long }, true},
		{"title one too long", func(m *Message) { m.Title = long + "a" }, false},
		{"title not UTF-8", func(m *Message) { m.Title = "a\xff" }, false},
		{"most choices", func(m *Message) { m.Choices = append(m.Choices, Choice{ID: "C", Label: "c"}) }, true},
		{"one choice too many", func(m *Message) {
			m.Choices = append(m.Choices, Choice{ID: "C", Label: "c"}, Choice{ID: "D", Label: "d"})
		}, false},
		{"choice without ID", func(m *Message) { m.Choices[0].ID = "" }, false},
		{"choice ID of the longest length", func(m *Message) { m.Choices[0].ID = strings.Repeat("A", MaxKeyLength) }, true},
		{"choice ID one too long", func(m *Message) { m.Choices[0].ID = strings.Repeat("A", MaxKeyLength+1) }, false},
		{"choice ID with a dot", func(m *Message) { m.Choices[0].ID = "HM.APPROVE" }, false},
		{"two choices with the same ID", func(m *Message) { m.Choices[1].ID = m.Choices[0].ID }, false},
		{"choice without label", func(m *Message) { m.Choices[0].Label = "" }, false},
		{"choice label one too long", func(m *Message) { m.Choices[0].Label = long + "a" }, false},
		{"choice label not UTF-8", func(m *Message) { m.Choices[0].Label = "\xff" }, false},
		{"no key", func(m *Message) { m.Key = "" }, true},
		{"key of the longest length", func(m *Message) { m.Key = strings.Repeat("k", MaxKeyLength) }, true},
		{"key one too long", func(m *Message) { m.Key = strings.Repeat("k", MaxKeyLength+1) }, false},
		{"key with a dash", func(m *Message) { m.Key = "hm-request" }, false},
		{"no link", func(m *Message) { m.Link = "" }, true},
		{"link to a path", func(m *Message) { m.Link = "/home_mandate" }, true},
		{"link to another scheme", func(m *Message) { m.Link = "intent://x" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := message()
			tc.change(&m)
			err := CheckMessage(m)
			if (err == nil) != tc.valid || err != nil && !errors.Is(err, ErrInvalidMessage) {
				t.Errorf("CheckMessage = %v, want valid %v", err, tc.valid)
			}
		})
	}
}

func TestCheckMessageDoesNotChangeIt(t *testing.T) {
	m := message()
	_ = CheckMessage(m)
	if !reflect.DeepEqual(m, message()) {
		t.Errorf("CheckMessage changed the message: %+v", m)
	}
}

func TestValidLink(t *testing.T) {
	exact := "https://ha.example.org/" + strings.Repeat("p", MaxLinkLength-len("https://ha.example.org/"))
	for link, want := range map[string]bool{
		"https://ha.example.org/home_mandate": true,
		"/home_mandate/request/1":             true,
		"/":                                   true,
		exact:                                 true,
		exact + "p":                           false,
		"":                                    false,
		"//evil.example.org/x":                false,
		"http://ha.example.org/":              false,
		"https://user@ha.example.org/":        false,
		"https:///path":                       false,
		"intent://scan/#Intent;end":           false,
		"https://ha.example.org/a b":          false,
		"https://ha.example.org/a\\b":         false,
		"/a\x7f":                              false,
		"/a\nb":                               false,
		"/a\u0085b":                           false, // C1 control (NEL)
		"/a\u009bb":                           false, // C1 control (CSI)
		"https://ha.example.org/a\u2028b":     false, // line separator
		"/a\u2029b":                           false, // paragraph separator
		"/a\u00e4b":                           true,  // a letter beyond ASCII is no control
		"home_mandate":                        false,
	} {
		if got := ValidLink(link); got != want {
			t.Errorf("ValidLink(%q) = %v, want %v", link, got, want)
		}
	}
}

// The message types are plain data: they come back from JSON the same.
func TestNotificationTypesTravelThroughJSON(t *testing.T) {
	bound := push()
	bound.Binding = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	for _, v := range []any{push(), bound, ChannelStatus{Channel: bound, State: ChannelAmbiguous, Name: "Pixel"}, message(), Answer{Adapter: "hass", User: "u1", Choice: "HM_APPROVE_00ff"},
		Dismissal{Adapter: "hass", User: "u1", Key: "hm_request_0123"}} {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out := reflect.New(reflect.TypeOf(v))
		if err := json.Unmarshal(data, out.Interface()); err != nil || !reflect.DeepEqual(out.Elem().Interface(), v) {
			t.Errorf("%T through JSON = %+v, %v; want %+v", v, out.Elem().Interface(), err, v)
		}
	}
}

// An unbound channel has the JSON of before bindings; a bound one adds its binding.
func TestChannelJSONNames(t *testing.T) {
	data, _ := json.Marshal(push())
	if want := `{"adapter":"hass","kind":"push","address":"mobile_app_pixel_9"}`; string(data) != want {
		t.Errorf("channel as JSON %s, want %s", data, want)
	}
	bound := push()
	bound.Binding = "dev1"
	data, _ = json.Marshal(bound)
	if want := `{"adapter":"hass","kind":"push","address":"mobile_app_pixel_9","binding":"dev1"}`; string(data) != want {
		t.Errorf("bound channel as JSON %s, want %s", data, want)
	}
}

// SameDevice compares channels without their bindings.
func TestSameDevice(t *testing.T) {
	a, b := push(), push()
	b.Binding = "dev1"
	if !SameDevice(a, b) {
		t.Error("a channel and its bound form differ")
	}
	b.Address = "mobile_app_other"
	if SameDevice(a, b) {
		t.Error("channels of two addresses are the same")
	}
}

func TestMessageJSONNames(t *testing.T) {
	data, _ := json.Marshal(message())
	want := `{"key":"hm_request_0123","title":"Approval needed","body":"Agent wants to unlock.\nExpand to answer.",` +
		`"choices":[{"id":"HM_APPROVE_00ff","label":"Allow","destructive":false},{"id":"HM_DENY_00ff","label":"Deny","destructive":true}],` +
		`"link":"https://ha.example.org/home_mandate/request/1","sticky":true}`
	if string(data) != want {
		t.Errorf("message as JSON:\n%s\nwant\n%s", data, want)
	}
}
