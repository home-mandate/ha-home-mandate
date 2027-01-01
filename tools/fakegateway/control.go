// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// maxControlBytes bounds the body of one request to the control port.
const maxControlBytes = 64 << 10

// View is what the control port tells of the house (GET /house).
type View struct {
	States map[string]platform.State `json:"states"`
	// Calls are all commands the core handed to the house, also those it refused.
	Calls         []house.Call                `json:"calls"`
	Notifications []house.Notification        `json:"notifications"`
	Board         map[string]platform.Message `json:"board"`
	// Rejected is what the core refused of the house: nothing, unless one of them is wrong.
	Rejected []platform.Rejection `json:"rejected"`
}

func viewOf(h *house.House) View {
	return View{States: h.States(), Calls: h.Calls(), Notifications: h.Notifications(), Board: h.Board(), Rejected: h.Rejected()}
}

// newControl is the control port of h:
//
//	GET  /house          the house now (View)
//	POST /press          {"user","choice"}        a person makes a choice of a notification
//	POST /answer         {"user","choice"}        an answer as it is, also to a message this house never had
//	POST /dismiss        {"user","key"}           a person removes a notification
//	POST /disconnect     {}                       the connection is lost
//	POST /reconnect      {}                       it is back
//	POST /rename-device  {"device","name","id"}   another name, with id also another ID
//	POST /rename-area    {"area","name"}
//	POST /available      {"device","available"}   the house reaches the device, or not
//	POST /next           {"fault"}                the next command fails or hangs (house.Fault)
//	POST /release        {}                       the commands that hang answer
//
// A POST answers 204, 400 for a body it does not take and 409 with the reason if the house
// refuses.
func newControl(h *house.House) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /house", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(viewOf(h)) // an error: the test went away
	})
	handle(mux, "/press", func(in struct{ User, Choice string }) error { return h.Press(in.User, in.Choice) })
	handle(mux, "/answer", func(in struct{ User, Choice string }) error { return h.Answer(in.User, in.Choice) })
	handle(mux, "/dismiss", func(in struct{ User, Key string }) error { return h.Dismiss(in.User, in.Key) })
	handle(mux, "/disconnect", func(struct{}) error { return h.Disconnect() })
	handle(mux, "/reconnect", func(struct{}) error { return h.Reconnect() })
	handle(mux, "/rename-device", func(in struct{ Device, Name, ID string }) error { return h.RenameDevice(in.Device, in.Name, in.ID) })
	handle(mux, "/rename-area", func(in struct{ Area, Name string }) error { return h.RenameArea(in.Area, in.Name) })
	handle(mux, "/available", func(in struct {
		Device    string
		Available *bool
	}) error {
		if in.Available == nil {
			return fmt.Errorf("%w: available is missing", errBody)
		}
		return h.SetAvailable(in.Device, *in.Available)
	})
	handle(mux, "/next", func(in struct{ Fault house.Fault }) error { return h.Next(in.Fault) })
	handle(mux, "/release", func(struct{}) error { h.Release(); return nil })
	return mux
}

var errBody = errors.New("invalid body")

// handle serves POST path: the body as an In, without unknown fields, handed to do.
func handle[In any](mux *http.ServeMux, path string, do func(In) error) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var in In
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxControlBytes))
		dec.DisallowUnknownFields()
		err := dec.Decode(&in)
		if err != nil {
			err = fmt.Errorf("%w: %w", errBody, err)
		} else {
			err = do(in)
		}
		switch {
		case errors.Is(err, errBody):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case err != nil:
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
}
