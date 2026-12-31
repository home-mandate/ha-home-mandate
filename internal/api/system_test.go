// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"net/http"
	"testing"
)

// The UI reads the operations as a list, also of an adapter that names none.
func TestSystemWithoutOperations(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Operations = nil
	var sys struct {
		HA struct {
			Commands []string `json:"commands"`
		} `json:"ha"`
	}
	h.ok(http.MethodGet, "/api/system", nil, &sys)
	if sys.HA.Commands == nil || len(sys.HA.Commands) != 0 {
		t.Errorf("commands %#v, want an empty list", sys.HA.Commands)
	}
}
