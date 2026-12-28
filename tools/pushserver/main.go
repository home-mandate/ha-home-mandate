// SPDX-License-Identifier: AGPL-3.0-or-later

// Command pushserver stands in for the push relay of Home Assistant's Companion App in the
// end-to-end tests (it is no part of Home-Mandate). A test registers a phone with Home
// Assistant whose push_url points here; Home Assistant's mobile_app integration posts
// every notification for the phone to it, and the test reads them back per push token.
//
// Each push Home Assistant posts carries the phone's registration, with its webhook ID, a
// secret of the phone. The server drops the registration as it arrives: it never keeps,
// returns or logs it.
//
//	pushserver -listen :8080
//	POST /push                  a push, as Home Assistant sends it
//	GET  /pushes[?token=TOKEN]  the pushes kept, oldest first
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	// maxPushBytes bounds the body of one push.
	maxPushBytes = 64 << 10
	// maxPushes is how many pushes the server keeps; older ones go.
	maxPushes = 10000
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "pushserver:", err)
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("pushserver", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", ":8080", "listen address")
	if err := flags.Parse(args); err != nil {
		return err
	}
	srv := &http.Server{Addr: *listen, Handler: newHandler(maxPushes), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// Push is what a phone would show of a notification.
type Push struct {
	Token   string   `json:"token"`
	Title   string   `json:"title"`
	Message string   `json:"message"`
	Tag     string   `json:"tag"`
	Actions []string `json:"actions"`
}

// incoming is the part of Home Assistant's push the server reads; registration_info is
// not decoded at all.
type incoming struct {
	Token   string `json:"push_token"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Data    struct {
		Tag     string `json:"tag"`
		Actions []struct {
			Action string `json:"action"`
		} `json:"actions"`
	} `json:"data"`
}

type handler struct {
	limit  int
	mu     sync.Mutex
	pushes []Push
}

func newHandler(limit int) http.Handler {
	h := &handler{limit: limit}
	mux := http.NewServeMux()
	mux.HandleFunc("/push", h.push)
	mux.HandleFunc("/pushes", h.list)
	return mux
}

func (h *handler) push(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in incoming
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBytes)).Decode(&in); err != nil || in.Token == "" {
		http.Error(w, "need a push of JSON with a push_token", http.StatusBadRequest)
		return
	}
	p := Push{Token: in.Token, Title: in.Title, Message: in.Message, Tag: in.Data.Tag, Actions: []string{}}
	for _, a := range in.Data.Actions {
		p.Actions = append(p.Actions, a.Action)
	}
	h.mu.Lock()
	h.pushes = append(h.pushes, p)
	if over := len(h.pushes) - h.limit; over > 0 {
		h.pushes = append([]Push(nil), h.pushes[over:]...)
	}
	h.mu.Unlock()
	// Home Assistant counts 200, 201 and 202 as delivered and reads a JSON object.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, "{}")
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := r.URL.Query().Get("token")
	h.mu.Lock()
	out := []Push{}
	for _, p := range h.pushes {
		if token == "" || p.Token == token {
			out = append(out, p)
		}
	}
	h.mu.Unlock()
	data, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
