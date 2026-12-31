// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"log/slog"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// homeAssistantSignIn makes the sign-ins of the Home Assistant adapter for cfg.
func homeAssistantSignIn(t *testing.T, cfg config.Config) func(callback string) (platform.SignIn, error) {
	t.Helper()
	if cfg.HAURL == "" {
		cfg.HAURL = "ws://localhost:1/api/websocket"
	}
	cfg.HAToken = "t"
	adapter, err := newHomeAssistant(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return adapter.Parts().SignIn
}
