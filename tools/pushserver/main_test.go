// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// webhookID stands for the secret Home Assistant puts into every push.
const webhookID = "5f4dcc3b5aa765d61d8327deb882cf995f4dcc3b5aa765d61d8327deb882cf99"

// push is a push as Home Assistant's mobile_app integration posts it.
func push(token, title string, actions ...string) string {
	var acts []map[string]string
	for _, a := range actions {
		acts = append(acts, map[string]string{"action": a, "title": a})
	}
	body, _ := json.Marshal(map[string]any{"message": "m", "title": title, "push_token": token,
		"data":              map[string]any{"tag": "hm_request_1", "actions": acts},
		"registration_info": map[string]string{"app_id": "io.example", "app_version": "1", "webhook_id": webhookID, "os_version": "16"}})
	return string(body)
}

func do(t *testing.T, h http.Handler, method, target, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	out, _ := io.ReadAll(rec.Body)
	return rec.Code, string(out)
}

// Pushes are kept per token with what a phone shows (title, message, tag, actions); the
// registration info, which carries the webhook ID, is dropped as it arrives.
func TestPushesAreKeptWithoutTheRegistration(t *testing.T) {
	h := newHandler(100)
	if code, body := do(t, h, http.MethodPost, "/push", push("token-a", "Approval needed", "YES", "NO")); code != http.StatusCreated || body != "{}" {
		t.Fatalf("push: %d %s", code, body)
	}
	do(t, h, http.MethodPost, "/push", push("token-b", "Other"))
	code, body := do(t, h, http.MethodGet, "/pushes?token=token-a", "")
	if code != http.StatusOK {
		t.Fatalf("pushes: %d %s", code, body)
	}
	if strings.Contains(body, webhookID) || strings.Contains(body, "registration_info") {
		t.Errorf("the registration was kept: %s", body)
	}
	var got []Push
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Token != "token-a" || got[0].Title != "Approval needed" || got[0].Message != "m" ||
		got[0].Tag != "hm_request_1" || strings.Join(got[0].Actions, ",") != "YES,NO" {
		t.Errorf("pushes %+v", got)
	}
	if _, all := do(t, h, http.MethodGet, "/pushes", ""); strings.Count(all, `"token"`) != 2 {
		t.Errorf("all pushes: %s", all)
	}
	if _, none := do(t, h, http.MethodGet, "/pushes?token=nobody", ""); none != "[]" {
		t.Errorf("no pushes: %s", none)
	}
}

// Anything but a push of JSON with a token, or a read of the pushes, is refused; the
// server keeps the newest pushes up to its limit.
func TestPushServerRefusesAndLimits(t *testing.T) {
	h := newHandler(2)
	for _, tc := range []struct {
		method, target, body string
		want                 int
	}{
		{http.MethodPost, "/push", "not json", http.StatusBadRequest},
		{http.MethodPost, "/push", `{"message":"m"}`, http.StatusBadRequest},
		{http.MethodPost, "/push", strings.Repeat(" ", maxPushBytes+1), http.StatusBadRequest},
		{http.MethodGet, "/push", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/pushes", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/elsewhere", "", http.StatusNotFound},
	} {
		if code, body := do(t, h, tc.method, tc.target, tc.body); code != tc.want {
			t.Errorf("%s %s: %d %s", tc.method, tc.target, code, body)
		}
	}
	for _, title := range []string{"1", "2", "3"} {
		do(t, h, http.MethodPost, "/push", push("t", title))
	}
	var got []Push
	_, body := do(t, h, http.MethodGet, "/pushes", "")
	if err := json.Unmarshal([]byte(body), &got); err != nil || len(got) != 2 || got[0].Title != "2" || got[1].Title != "3" {
		t.Errorf("kept %s %v", body, err)
	}
}

func TestRunNeedsAValidListenAddress(t *testing.T) {
	if err := run([]string{"-listen", "256.0.0.1:x"}, io.Discard); err == nil {
		t.Error("ran on an invalid address")
	}
	if err := run([]string{"-unknown"}, io.Discard); err == nil {
		t.Error("ran with an unknown flag")
	}
}
