// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// FuzzToolArguments: the arguments of perform_action as an agent sends them, through the
// same steps as the gateway (exactParams, requestParameters, buildCall), for every
// action of the vocabulary. Nothing panics, every refusal is a defined error, a call that
// can be built has a fingerprint and only declared parameters, the value that would be
// executed is the value that was evaluated, and a thermostat's own range lets exactly the
// temperatures inside it pass (checkSetpointRange).
func FuzzToolArguments(f *testing.F) {
	type target struct{ category, action string }
	var targets []target
	categories := make([]string, 0, len(vocabulary))
	for c := range vocabulary {
		categories = append(categories, c)
	}
	slices.Sort(categories)
	for _, c := range categories {
		for _, a := range actionsOf(c) {
			targets = append(targets, target{c, a})
		}
	}
	units := []string{celsius, fahrenheit, "", "K"}
	for _, seed := range []string{
		`{"entity_id":"light.kitchen","action":"set","params":{"brightness":40}}`,
		`{"params":{"brightness":50.00000000000000000001}}`, `{"params":{"brightness_pct":40}}`,
		`{"params":{"temperature":2150}}`, `{"params":{"temperature":21.5}}`, `{"params":{"temperature":-525e0}}`,
		`{"params":{"temperature":1e99}}`, `{"params":{"temperature_f":7000}}`, `{"params":{"temperature_low_f":6400,"temperature_high_f":7200}}`,
		`{"params":{"mode":"auto"}}`, `{"params":{"hvac_mode":"heat_cool"}}`, `{"params":{"position":"30"}}`, `{"params":{"volume":29}}`,
		`{"params":{"volume_level":0.29}}`, `{"params":{"mode":"night"}}`, `{"params":{"code":"1234"}}`, `{"params":null}`, `{"params":[]}`,
		`{"params":{"a":1},"params":{"temperature":2000}}`, `{"params":{"temperature":2000,"temperature":"x"}}`,
		`[]`, `{"params":{"color_temp_kelvin":3000,"brightness":-0}}`, `{"params":{"temperature":21}}`,
		`{"params":{"temperature_low":700,"temperature_high":3501}}`,
	} {
		f.Add([]byte(seed), uint8(0), uint8(0))
	}
	f.Fuzz(func(t *testing.T, args []byte, which, unitIndex uint8) {
		tg := targets[int(which)%len(targets)]
		unit := units[int(unitIndex)%len(units)]
		params, err := exactParams(&sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(args)}})
		if err != nil {
			return
		}
		evaluated, evalErr := requestParameters(tg.category, tg.action, params, unit)
		if evalErr != nil && !errors.Is(evalErr, errInvalidParams) && !errors.Is(evalErr, errTemperatureUnitUnknown) {
			t.Fatalf("%s %s: undefined error %v", tg.category, tg.action, evalErr)
		}
		call, err := buildCall("x.fuzz", "", tg.category, tg.action, params, unit)
		if err != nil {
			if !errors.Is(err, errInvalidParams) && !errors.Is(err, errNotSupported) {
				t.Fatalf("%s %s: undefined error %v", tg.category, tg.action, err)
			}
			return
		}
		if call.EntityID != "x.fuzz" || call.Category != tg.category || call.Action != tg.action || call.Unit != unit {
			t.Fatalf("call %+v", call)
		}
		// Every call has a fingerprint and a command of the contract's shape.
		if fingerprint(call) == "" {
			t.Fatalf("no fingerprint for %+v", call)
		}
		now := time.Now()
		if c, err := newCommand(call, now.Add(time.Minute)); err != nil || platform.CheckCommand(c, coreVocabulary{}, now) != nil {
			t.Fatalf("command of %+v: %+v, %v", call, c, err)
		}
		spec, _ := specFor(tg.category, tg.action, unit)
		for name := range call.Params {
			if _, declared := spec.params[name]; !declared {
				t.Fatalf("undeclared parameter %q in %+v", name, call)
			}
		}
		if evalErr != nil {
			return // the decision refuses it (performAction passes evalErr on)
		}
		// The parameters of the evaluation are exactly those executed, with the same values.
		if len(evaluated) != len(call.Params) {
			t.Fatalf("evaluated %v, executed %v", evaluated, call.Params)
		}
		for name, value := range call.Params {
			got, ok := evaluated[name]
			if !ok {
				t.Fatalf("%s is executed but was not evaluated: %+v", name, call)
			}
			n, isInt := got.AsInteger()
			text, isText := got.AsString()
			if want, ok := value.(int64); !ok && value != text || ok && (!isInt || n != want) || !isInt && !isText {
				t.Fatalf("%s: executed %v, evaluated %v", name, value, got)
			}
		}
		// On a thermostat of 7 to 35 degrees (45 to 95 in a Fahrenheit household) a
		// temperature passes only inside the range, and a refusal is invalid_params.
		low, high := int64(700), int64(3500)
		readings := setpointReadings(7, 35, unit)
		if unit == fahrenheit {
			low, high, readings = 4500, 9500, setpointReadings(45, 95, unit)
		}
		rangeErr := checkSetpointRange(tg.category, tg.action, evaluated, readings, unit)
		if rangeErr != nil && !errors.Is(rangeErr, errInvalidParams) {
			t.Fatalf("%s %s: undefined error %v", tg.category, tg.action, rangeErr)
		}
		outside := false
		for name, value := range call.Params {
			if n, ok := value.(int64); ok && tg.category == "climate" && spec.params[name].unit != "" && (n < low || n > high) {
				outside = true
			}
		}
		if outside != (rangeErr != nil) {
			t.Fatalf("%s %s %v: outside the thermostat's range %t, refused %v", tg.category, tg.action, call.Params, outside, rangeErr)
		}
	})
}

// FuzzGatewayRequest: any body an agent posts to the MCP endpoint, with or without its
// token, is answered without a panic and without a 5xx, and it reaches Home Assistant
// only for what the mandate allows: the voice assistant's lights and thermostat (locks
// need an approval, which this gateway cannot ask for; cameras and the alarm are
// denied). In the inputs, ENTITY stands for a device of the catalog, so that the fuzzer
// reaches the decisions behind it.
func FuzzGatewayRequest(f *testing.F) {
	// The hourly limit runs on the gateway's clock, which moves on by more than one
	// action's share of the limit per input: the limit never refuses everything.
	h := newHarness(f, func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 1000} })
	h.limiterNow = h.now.Now
	h.serve(h.log)
	handler := h.gw.Handler()
	entities := []string{"light.kitchen", "lock.front_door", "camera.porch", "alarm_control_panel.home", "climate.living_room", "number.wallbox", "light.nowhere"}
	allowed := map[string]bool{"light.kitchen": true, "climate.living_room": true}
	call := func(tool, args string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`)
	}
	for _, seed := range [][]byte{
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`),
		[]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`),
		call("list_devices", `{}`),
		call("list_devices", `{"area":"kitchen","query":"Kü\u0301che"}`),
		call("get_state", `{"entity_id":"ENTITY"}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"turn_on"}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"set","params":{"brightness":40}}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"set","params":{"brightness_pct":40}}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"set_temperature","params":{"temperature":2100}}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"unlock","reason":"parcel","idempotency_key":"k-1"}`),
		call("perform_action", `{"entity_id":"ENTITY","action":"turn_on","params":{"brightness":1e400}}`),
		call("approval_status", `{"approval_id":"x"}`),
		call("approval_cancel", `{"approval_id":"x"}`),
		call("list_my_permissions", `{}`),
		call("perform_action", `null`),
		[]byte(`[` + string(call("list_my_permissions", `{}`)) + `]`),
		[]byte(`{"jsonrpc":"1.0","id":null}`), []byte(`{`), []byte(``),
	} {
		f.Add(seed, uint8(0), true)
	}
	f.Fuzz(func(t *testing.T, body []byte, entity uint8, withToken bool) {
		body = bytes.ReplaceAll(body, []byte("ENTITY"), []byte(entities[int(entity)%len(entities)]))
		h.now.advance(4 * time.Second)
		before := len(h.ha.recorded())
		req := httptest.NewRequest(http.MethodPost, Path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if withToken {
			req.Header.Set("Authorization", "Bearer "+h.token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code >= http.StatusInternalServerError {
			t.Fatalf("status %d for %q: %s", rec.Code, body, rec.Body)
		}
		calls := h.ha.recorded()[before:]
		if !withToken && len(calls) > 0 {
			t.Fatalf("calls without a token: %+v", calls)
		}
		for _, c := range calls {
			if !allowed[c.Target.ID] {
				t.Fatalf("call the mandate does not allow: %+v for %q", c, body)
			}
		}
	})
}
