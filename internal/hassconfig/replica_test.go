// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

const (
	ownerID      = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	gatewayUser  = "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b"
	leftoverBell = "hm_approval_00112233445566778899aabbccddeeff"
)

// replica is a Home Assistant for the tests of the whole gateway: it answers the WebSocket
// API with a small household.
type replica struct {
	mu sync.Mutex
	// calls are the service calls received, as domain.service.
	calls []string
	// failConfig and failUser make that many get_config and auth/current_user commands
	// fail; negative: all of them.
	failConfig, failUser int
	// starting is how many answers to get_config say Home Assistant is still starting.
	starting int
	// startsOnceAsked keeps Home Assistant starting until get_services was asked for after
	// the gateway's own user: the reads before that may be those the gateway repeats anyway
	// once its subscriptions are confirmed.
	startsOnceAsked bool
	// lateServices counts the answers to get_services without the phone's service, given
	// until Home Assistant said it has started.
	lateServices int
	started      bool
	// asked are the commands received in order, get_config with the state it answered.
	asked []string
	// phoneName is the name Markus' phone registered with, "" for Markus.
	phoneName string
	// offered is the notify service Home Assistant offers for the phone, "" for its name's.
	offered string
	// registryChanged sends device_registry_updated to the connection that subscribed it.
	registryChanged func()
	// gone refuses new connections; drop ends the one there is.
	gone bool
	drop func()
	// refused are the event types whose subscription is refused; rejectToken refuses the
	// access token.
	refused     []string
	rejectToken bool
}

// leave ends the connection and takes no new one, as Home Assistant while it restarts,
// until away is false.
func (f *replica) leave(away bool) {
	f.mu.Lock()
	f.gone = away
	drop := f.drop
	f.mu.Unlock()
	if away {
		drop()
	}
}

// set changes f while it runs.
func (f *replica) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// phone is the name of Markus' phone and the notify service Home Assistant offers for it.
func (f *replica) phone() (name, service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = cmp.Or(f.phoneName, "Markus")
	return name, cmp.Or(f.offered, "mobile_app_"+strings.ToLower(strings.ReplaceAll(name, " ", "_")))
}

// touchPhone gives the phone name, as its app does, and tells of a change of the registry.
func (f *replica) touchPhone(name string) {
	f.mu.Lock()
	f.phoneName = name
	tell := f.registryChanged
	f.mu.Unlock()
	tell()
}

// offer sets the notify service offered, without telling anything, as Home Assistant does.
func (f *replica) offer(service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offered = service
}

// fails tells whether the command with *remaining failures left fails now.
func (f *replica) fails(remaining *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *remaining == 0 {
		return false
	}
	if *remaining > 0 {
		*remaining--
	}
	return true
}

// keepsStarting tells whether startsOnceAsked still holds the start back.
func (f *replica) keepsStarting() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.startsOnceAsked {
		return false
	}
	self := slices.Index(f.asked, "auth/current_user")
	return self < 0 || !slices.Contains(f.asked[self:], "get_services")
}

func (f *replica) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gone := f.gone
	f.mu.Unlock()
	if gone {
		http.Error(w, "gone", http.StatusBadGateway)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	f.mu.Lock()
	f.drop = func() { _ = conn.CloseNow() }
	f.mu.Unlock()
	ctx := r.Context()
	write := func(v any) {
		data, _ := json.Marshal(v)
		_ = conn.Write(ctx, websocket.MessageText, data)
	}
	write(map[string]any{"type": "auth_required"})
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	f.mu.Lock()
	rejected, refused := f.rejectToken, f.refused
	f.mu.Unlock()
	if rejected {
		write(map[string]any{"type": "auth_invalid", "message": "Invalid access token or password"})
		return
	}
	write(map[string]any{"type": "auth_ok", "ha_version": "2026.9.4"})
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg map[string]any
		_ = json.Unmarshal(data, &msg)
		id, typ := msg["id"], msg["type"]
		f.ask(typ)
		var result any = nil
		switch typ {
		case "ping":
			write(map[string]any{"id": id, "type": "pong"})
			continue
		case "get_config":
			if f.fails(&f.failConfig) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unknown_error", "message": "starting"}})
				continue
			}
			state := "RUNNING"
			if f.fails(&f.starting) || f.keepsStarting() {
				state = "STARTING"
			}
			f.mu.Lock()
			f.started = f.started || state == "RUNNING"
			f.mu.Unlock()
			f.ask("get_config:" + state)
			result = map[string]any{"state": state, "version": "2026.9.4", "time_zone": "Europe/Berlin", "language": "de", "country": "DE",
				"unit_system": map[string]string{"temperature": "°C", "length": "km"}}
		case "auth/current_user":
			if f.fails(&f.failUser) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unknown_error", "message": "starting"}})
				continue
			}
			result = map[string]any{"id": gatewayUser, "name": "Home-Mandate", "is_admin": true}
		case "config/auth/list":
			result = []map[string]any{{"id": ownerID, "name": "Markus", "is_owner": true, "is_active": true, "group_ids": []string{"system-admin"}},
				{"id": gatewayUser, "name": "Home-Mandate", "is_active": true, "group_ids": []string{"system-admin"}}}
		case "persistent_notification/get":
			result = []map[string]any{{"notification_id": leftoverBell}, {"notification_id": "someone_else"}}
		case "call_service":
			f.mu.Lock()
			f.calls = append(f.calls, msg["domain"].(string)+"."+msg["service"].(string))
			f.mu.Unlock()
			result = map[string]any{}
		case "config/device_registry/list": // Markus' phone: the gateway checks it before every send (#297)
			name, _ := f.phone()
			result = []map[string]any{{"id": "dev-markus", "name": name, "identifiers": [][]string{{"mobile_app", "app-markus"}}}}
		case "get_services": // and the notify service Home Assistant offers for it
			_, service := f.phone()
			notify := map[string]any{service: map[string]any{}}
			f.mu.Lock()
			if !f.started {
				f.lateServices++
				notify = map[string]any{}
			}
			f.mu.Unlock()
			result = map[string]any{"notify": notify}
		case "subscribe_events":
			event, _ := msg["event_type"].(string)
			if slices.Contains(refused, event) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unauthorized", "message": "Unauthorized"}})
				continue
			}
			if msg["event_type"] == "device_registry_updated" {
				f.mu.Lock()
				f.registryChanged = func() {
					write(map[string]any{"id": id, "type": "event", "event": map[string]any{"event_type": "device_registry_updated", "data": map[string]any{"action": "update", "device_id": "dev-markus"}}})
				}
				f.mu.Unlock()
			}
		case "get_states":
			result = []map[string]any{{"entity_id": "light.hall", "state": "on", "attributes": map[string]any{"friendly_name": "Hall light"}}}
		case "config/entity_registry/list", "config/area_registry/list":
			result = []any{}
		}
		write(map[string]any{"id": id, "type": "result", "success": true, "result": result})
	}
}

func (f *replica) ask(typ any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := typ.(string); ok {
		f.asked = append(f.asked, s)
	}
}

func (f *replica) askedSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func (f *replica) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}
