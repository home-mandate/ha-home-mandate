// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/adaptertest"
)

// The adapter of Home Assistant keeps the contract of the platform package, on a fake
// Home Assistant with a small household.
func TestTheAdapterKeepsTheContract(t *testing.T) {
	adaptertest.Run(t, adaptertest.Config{Vocabulary: contractVocabulary{}, New: newContractPlatform})
}

// contractVocabulary are the categories and actions the executor knows, and read.
type contractVocabulary struct{}

func (contractVocabulary) Category(category string) bool {
	return commandSpecs[category] != nil || slices.Contains([]string{"camera", "sensor", "other"}, category)
}

func (v contractVocabulary) Action(category, action string) bool {
	_, ok := commandSpecs[category][action]
	return ok || action == "read" && v.Category(category)
}

// The devices and people of contractHA.
const (
	contractLamp   = "light.kitchen"
	contractPerson = "resident"
)

// contractHA is a fake Home Assistant that keeps what it was told: the service calls for
// devices, and the notifications of the phone and the bell.
type contractHA struct {
	*fakeHA
	auth *fakeHAAuth

	mu       sync.Mutex
	renamed  int
	lampOn   bool
	lampAway bool // Home Assistant does not reach the lamp
	commands int
	hold     chan struct{} // if set, the next command waits for it
	silent   chan struct{} // if set, no question is answered before it is closed
	phone    []platform.Message
	bell     map[string]platform.Message
	codes    int
}

func newContractPlatform(t testing.TB) adaptertest.Platform {
	h := &contractHA{fakeHA: newFakeHA(t), auth: newFakeHAAuth(t), bell: map[string]platform.Message{}}
	h.auth.set(http.StatusOK, `{"access_token":"`+fakeToken+`","refresh_token":"ha-refresh"}`)
	h.auth.codes = map[string]bool{}
	h.answer()
	// The sign-in asks Home Assistant who signed in, on a connection with that token.
	people := newFakeHA(t)
	people.handle("auth/current_user", func(fakeMsg) (any, *CommandError) {
		return map[string]any{"id": contractPerson, "name": "Resident"}, nil
	})

	a, err := NewAdapter(AdapterConfig{RetryMin: time.Millisecond, Slug: "local_home_mandate",
		Connection: Config{URL: h.url(), Token: platform.Secret(fakeToken), ReconnectMin: time.Millisecond, ReconnectMax: 5 * time.Millisecond,
			Logger: slog.New(slog.DiscardHandler)},
		SignIn: SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org", HTTPURL: h.auth.srv.URL,
			WebSocketURL: people.url(), Roots: h.auth.roots()}})
	if err != nil {
		t.Fatal(err)
	}
	return adaptertest.Platform{
		Adapter:         a,
		Disconnect:      func() { h.set(func(f *fakeHA) { f.authMode = "away" }); h.dropAll() },
		Reconnect:       func() { h.set(func(f *fakeHA) { f.authMode = "ok" }) },
		ChangeDirectory: h.rename,
		ChangeState:     h.change,
		Command: platform.Command{Target: platform.Target{ID: contractLamp, Identity: "reg-kitchen", Category: "light"}, Action: "set",
			Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}},
		Commands:     func() int { h.mu.Lock(); defer h.mu.Unlock(); return h.commands },
		HoldCommands: func() func() { return h.gate(&h.hold) },
		Silent:       func() func() { return h.gate(&h.silent) },
		Channel:      phone(),
		Shown:        func() []platform.Message { h.mu.Lock(); defer h.mu.Unlock(); return slices.Clone(h.phone) },
		Press: func(subject, choice string) {
			h.pushEvent(EventMobileAppNotificationAction, map[string]any{"data": map[string]any{"action": choice}, "context": map[string]any{"user_id": subject}})
		},
		Dismiss: func(subject, key string) {
			h.pushEvent(EventMobileAppNotificationCleared, map[string]any{"data": map[string]any{"tag": key}, "context": map[string]any{"user_id": subject}})
		},
		Person: contractPerson,
		Hints:  func() map[string]platform.Message { h.mu.Lock(); defer h.mu.Unlock(); return maps.Clone(h.bell) },
		SignIn: func(address string) (string, string) { return h.signIn(t, address) },
		Request: func(subjects ...string) *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, s := range subjects {
				r.Header.Add(ingressUserHeader, s)
			}
			return r
		},
	}
}

// answer makes h answer everything the adapter asks.
func (h *contractHA) answer() {
	list := func(rows ...any) func(fakeMsg) (any, *CommandError) {
		return func(fakeMsg) (any, *CommandError) { return rows, nil }
	}
	for typ, fn := range map[string]func(fakeMsg) (any, *CommandError){
		"get_config":                  berlinConfig,
		"auth/current_user":           func(fakeMsg) (any, *CommandError) { return map[string]any{"id": "own", "name": "Home-Mandate"}, nil },
		"get_states":                  func(fakeMsg) (any, *CommandError) { return h.states(), nil },
		"config/entity_registry/list": list(map[string]any{"id": "reg-kitchen", "entity_id": contractLamp, "area_id": "kitchen"}, map[string]any{"id": "reg-tracker", "entity_id": "device_tracker.pixel", "device_id": "dev-pixel"}),
		"config/device_registry/list": list(map[string]any{"id": "dev-pixel", "name": "Pixel 9", "identifiers": [][]string{{"mobile_app", "app-pixel"}}}),
		"config/area_registry/list":   list(map[string]any{"area_id": "kitchen", "name": "Kitchen", "floor_id": "ground"}),
		"config/floor_registry/list":  list(map[string]any{"floor_id": "ground", "name": "Ground floor"}),
		"config/auth/list": list(map[string]any{"id": contractPerson, "name": "Resident", "is_owner": true, "is_active": true},
			map[string]any{"id": "own", "name": "Home-Mandate", "is_active": true, "group_ids": []string{groupAdmin}},
			map[string]any{"id": "supervisor", "name": "Supervisor", "is_active": true, "system_generated": true, "group_ids": []string{groupAdmin}}),
		"get_services": func(fakeMsg) (any, *CommandError) {
			return map[string]any{"notify": map[string]any{"mobile_app_pixel_9": map[string]any{}}}, nil
		},
		"persistent_notification/get": func(fakeMsg) (any, *CommandError) { return h.hints(), nil },
		"call_service":                h.call,
	} {
		h.handle(typ, func(m fakeMsg) (any, *CommandError) {
			h.mu.Lock()
			silent := h.silent
			h.mu.Unlock()
			if silent != nil {
				<-silent
			}
			return fn(m)
		})
	}
}

// gate sets *to to a channel that release closes.
func (h *contractHA) gate(to *chan struct{}) (release func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	gate := make(chan struct{})
	*to = gate
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		close(gate)
		if *to == gate {
			*to = nil
		}
	}
}

func (h *contractHA) lamp() map[string]any {
	state := "off"
	if h.lampOn {
		state = "on"
	}
	if h.lampAway {
		state = "unavailable"
	}
	return map[string]any{"entity_id": contractLamp, "state": state, "attributes": map[string]any{
		"friendly_name": "Lamp " + strconv.Itoa(h.renamed), "supported_color_modes": []string{"brightness"}}}
}

func (h *contractHA) states() []any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return []any{h.lamp(),
		map[string]any{"entity_id": "device_tracker.pixel", "state": "home", "attributes": map[string]any{}},
		map[string]any{"entity_id": "person.resident", "state": "home", "attributes": map[string]any{
			"friendly_name": "Resident", "user_id": contractPerson, "device_trackers": []string{"device_tracker.pixel"}}}}
}

func (h *contractHA) hints() []any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []any{map[string]any{"notification_id": "somebody_elses"}}
	for id := range h.bell {
		out = append(out, map[string]any{"notification_id": id})
	}
	return out
}

// rename gives the lamp another name, as the entity registry tells.
func (h *contractHA) rename() {
	h.mu.Lock()
	h.renamed++
	h.mu.Unlock()
	h.pushEvent("entity_registry_updated", map[string]any{"data": map[string]any{"action": "update", "entity_id": contractLamp}})
}

// change takes the lamp out of reach, or back with the other state than it had.
func (h *contractHA) change() {
	h.mu.Lock()
	h.lampAway = !h.lampAway
	if !h.lampAway {
		h.lampOn = !h.lampOn
	}
	lamp := h.lamp()
	h.mu.Unlock()
	h.pushEvent(EventStateChanged, map[string]any{"data": map[string]any{"entity_id": contractLamp, "new_state": lamp}})
}

// call is call_service for a phone, the bell or a device.
func (h *contractHA) call(m fakeMsg) (any, *CommandError) {
	data, _ := m["service_data"].(map[string]any)
	h.mu.Lock()
	switch m["domain"] {
	case "notify":
		defer h.mu.Unlock()
		h.notify(data)
		return map[string]any{}, nil
	case "persistent_notification":
		defer h.mu.Unlock()
		id, _ := data["notification_id"].(string)
		if m["service"] == "dismiss" {
			delete(h.bell, id)
			return map[string]any{}, nil
		}
		h.bell[id] = platform.Message{Title: fmt.Sprint(data["title"]), Body: fmt.Sprint(data["message"])}
		return map[string]any{}, nil
	}
	h.commands++
	hold := h.hold
	h.hold = nil
	h.mu.Unlock()
	if hold != nil {
		<-hold
	}
	return map[string]any{}, nil
}

// notify is what the Companion App does with a notification; h.mu is held.
func (h *contractHA) notify(data map[string]any) {
	extra, _ := data["data"].(map[string]any)
	tag, _ := extra["tag"].(string)
	if tag != "" {
		h.phone = slices.DeleteFunc(slices.Clone(h.phone), func(m platform.Message) bool { return m.Key == tag })
	}
	if data["message"] == clearNotification {
		return
	}
	shown := platform.Message{Key: tag, Title: fmt.Sprint(data["title"]), Body: fmt.Sprint(data["message"])}
	actions, _ := extra["actions"].([]any)
	for _, a := range actions {
		action, _ := a.(map[string]any)
		shown.Choices = append(shown.Choices, platform.Choice{ID: fmt.Sprint(action["action"]), Label: fmt.Sprint(action["title"]), Destructive: action["destructive"] == true})
	}
	h.phone = append(h.phone, shown)
}

// signIn is the sign-in at Home Assistant's page address, which sends back a code that is
// good once.
func (h *contractHA) signIn(t testing.TB, address string) (code, state string) {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	h.auth.mu.Lock()
	defer h.auth.mu.Unlock()
	h.codes++
	code = fmt.Sprintf("code-%d", h.codes)
	h.auth.codes[code] = true
	return code, u.Query().Get("state")
}
