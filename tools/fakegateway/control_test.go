// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

func post(c http.Handler, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func view(t *testing.T, c http.Handler) View {
	t.Helper()
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/house", nil))
	var v View
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return v
}

func TestTheControlPortMovesTheHouse(t *testing.T) {
	h, err := house.New(house.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := newControl(h)
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/available", `{"device":"hall/lamp","available":false}`, http.StatusNoContent},
		{"/available", `{"device":"hall/lamp"}`, http.StatusBadRequest},
		{"/available", `{"device":"cellar/lamp","available":false}`, http.StatusConflict},
		{"/rename-device", `{"device":"kitchen/lamp","name":"Ceiling","id":"kitchen/ceiling"}`, http.StatusNoContent},
		{"/rename-area", `{"area":"hall","name":"Entrance"}`, http.StatusNoContent},
		{"/rename-area", `{"area":"cellar","name":"Cellar"}`, http.StatusConflict},
		{"/next", `{"fault":"hang"}`, http.StatusNoContent},
		{"/next", `{"fault":"explode"}`, http.StatusConflict},
		{"/release", `{}`, http.StatusNoContent},
		{"/press", `{"user":"admin-approver","choice":"x"}`, http.StatusConflict},
		{"/answer", `{"user":"admin-approver","choice":"x"}`, http.StatusConflict}, // it does not run
		{"/dismiss", `{"user":"admin-approver","key":"x"}`, http.StatusConflict},
		{"/disconnect", `{}`, http.StatusNoContent},
		{"/disconnect", `{}`, http.StatusConflict},
		{"/reconnect", `{}`, http.StatusNoContent},
		{"/reconnect", `{"now":true}`, http.StatusBadRequest},
		{"/reconnect", ``, http.StatusBadRequest},
		{"/open-sesame", `{}`, http.StatusNotFound},
	} {
		if rec := post(c, tc.path, tc.body); rec.Code != tc.want {
			t.Errorf("%s %s = %d %s, want %d", tc.path, tc.body, rec.Code, rec.Body, tc.want)
		}
	}
	v := view(t, c)
	if _, ok := v.States["kitchen/ceiling"]; !ok || v.States[house.HallLamp].Available {
		t.Errorf("states %+v", v.States)
	}
}
