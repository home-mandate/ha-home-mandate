// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// haUser is a test user of Home Assistant (TESTING.md §3).
type haUser struct {
	name, password string
	admin          bool
	id             string
	token          string // access token, to fire answers as this user
}

// The test users of TESTING.md §3.
const (
	adminApprover = "admin-approver"
	adminOther    = "admin-other"
	userPlain     = "user-plain"
)

// haConn is a WebSocket connection to Home Assistant for test set-up and observation.
type haConn struct {
	conn *websocket.Conn
	id   int
}

func dialHA(ctx context.Context, token string) (*haConn, error) {
	wsURL := "wss" + strings.TrimPrefix(env.haURL, "https") + "/api/websocket"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: httpClient()})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(16 << 20)
	c := &haConn{conn: conn}
	if _, err := c.read(ctx); err != nil { // auth_required
		conn.CloseNow()
		return nil, err
	}
	if err := c.write(ctx, map[string]any{"type": "auth", "access_token": token}); err != nil {
		conn.CloseNow()
		return nil, err
	}
	if m, err := c.read(ctx); err != nil || m["type"] != "auth_ok" {
		conn.CloseNow()
		return nil, fmt.Errorf("auth: %v %v", m["type"], err)
	}
	return c, nil
}

func (c *haConn) read(ctx context.Context) (map[string]any, error) {
	_, data, err := c.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(data, &m)
}

func (c *haConn) write(ctx context.Context, v any) error {
	data, _ := json.Marshal(v)
	return c.conn.Write(ctx, websocket.MessageText, data)
}

// command sends one command and returns its result.
func (c *haConn) command(ctx context.Context, cmd map[string]any) (any, error) {
	c.id++
	cmd["id"] = c.id
	if err := c.write(ctx, cmd); err != nil {
		return nil, err
	}
	for {
		m, err := c.read(ctx)
		if err != nil {
			return nil, err
		}
		if m["type"] != "result" || int(m["id"].(float64)) != c.id {
			continue
		}
		if m["success"] != true {
			return nil, fmt.Errorf("%s: %v", cmd["type"], m["error"])
		}
		return m["result"], nil
	}
}

// confirmHTTPConfig confirms Home Assistant's HTTP configuration, as a human does after
// changing it. Home Assistant 2026.9 takes the http section of configuration.yaml (TLS) as
// a pending configuration on its first start and, unless it is confirmed within five
// minutes, reverts to the stable one without TLS and restarts: every scenario that runs
// after that mark would find Home Assistant gone, then speaking plain HTTP.
func confirmHTTPConfig() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		return err
	}
	defer c.conn.CloseNow()
	conf, err := c.command(ctx, map[string]any{"type": "http/config"})
	if err != nil {
		return err
	}
	if m, ok := conf.(map[string]any); !ok || m["pending"] == nil {
		return nil // nothing to confirm (an older Home Assistant, or already stable)
	}
	_, err = c.command(ctx, map[string]any{"type": "http/config/promote"})
	return err
}

// createUsers adds admin-approver, admin-other and user-plain with access tokens.
func createUsers() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		return err
	}
	defer c.conn.CloseNow()
	env.users = map[string]*haUser{}
	for _, u := range []*haUser{{name: adminApprover, admin: true}, {name: adminOther, admin: true}, {name: userPlain}} {
		group := "system-users"
		if u.admin {
			group = "system-admin"
		}
		res, err := c.command(ctx, map[string]any{"type": "config/auth/create", "name": u.name, "group_ids": []string{group}})
		if err != nil {
			return err
		}
		u.id = res.(map[string]any)["user"].(map[string]any)["id"].(string)
		u.password = "e2e-" + env.id + "-" + u.name
		if _, err := c.command(ctx, map[string]any{"type": "config/auth_provider/homeassistant/create",
			"user_id": u.id, "username": u.name, "password": u.password}); err != nil {
			return err
		}
		code, err := haLogin(env.haURL+"/", env.haURL+"/?auth_callback=1", u)
		if err != nil {
			return err
		}
		if u.token, err = exchangeHACode(code, env.haURL+"/"); err != nil {
			return err
		}
		env.secrets = append(env.secrets, u.password, u.token)
		env.users[u.name] = u
	}
	return nil
}

// haLogin signs u in through Home Assistant's login flow, as its sign-in page does, and
// returns the authorization code for clientID.
func haLogin(clientID, redirectURI string, u *haUser) (string, error) {
	post := func(path string, body map[string]any) (map[string]any, error) {
		data, _ := json.Marshal(body)
		resp, err := httpClient().Post(env.haURL+path, "application/json", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, fmt.Errorf("%s: status %d: %w", path, resp.StatusCode, err)
		}
		return out, nil
	}
	flow, err := post("/auth/login_flow", map[string]any{"client_id": clientID, "handler": []any{"homeassistant", nil}, "redirect_uri": redirectURI})
	if err != nil {
		return "", err
	}
	flowID, _ := flow["flow_id"].(string)
	if flowID == "" {
		return "", fmt.Errorf("login flow: %v", flow)
	}
	res, err := post("/auth/login_flow/"+flowID, map[string]any{"username": u.name, "password": u.password, "client_id": clientID})
	if err != nil {
		return "", err
	}
	code, _ := res["result"].(string)
	if res["type"] != "create_entry" || code == "" {
		return "", fmt.Errorf("login flow: %v", res)
	}
	return code, nil
}

func exchangeHACode(code, clientID string) (string, error) {
	resp, err := httpClient().PostForm(env.haURL+"/auth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var tokens struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil || tokens.AccessToken == "" {
		return "", fmt.Errorf("token: status %d, %v", resp.StatusCode, err)
	}
	return tokens.AccessToken, nil
}

// notification is a notify service call seen in Home Assistant.
type notification struct {
	Service string
	Title   string
	Message string
	Actions []string
	Tag     string // data.tag, empty without one
}

// watchNotifications reports every notify service call from now on.
func watchNotifications(t *testing.T) <-chan notification {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		c.conn.CloseNow()
	})
	if _, err := c.command(ctx, map[string]any{"type": "subscribe_events", "event_type": "call_service"}); err != nil {
		t.Fatal(err)
	}
	ch := make(chan notification, 16)
	go func() {
		for {
			m, err := c.read(ctx)
			if err != nil {
				return
			}
			var ev struct {
				Event struct {
					Data struct {
						Domain      string `json:"domain"`
						Service     string `json:"service"`
						ServiceData struct {
							Title   string `json:"title"`
							Message string `json:"message"`
							Data    struct {
								Actions []struct {
									Action string `json:"action"`
								} `json:"actions"`
								Tag string `json:"tag"`
							} `json:"data"`
						} `json:"service_data"`
					} `json:"data"`
				} `json:"event"`
			}
			raw, _ := json.Marshal(m)
			if json.Unmarshal(raw, &ev) != nil || ev.Event.Data.Domain != "notify" || !strings.HasPrefix(ev.Event.Data.Service, "mobile_app_") {
				continue
			}
			n := notification{Service: ev.Event.Data.Service, Title: ev.Event.Data.ServiceData.Title, Message: ev.Event.Data.ServiceData.Message,
				Tag: ev.Event.Data.ServiceData.Data.Tag}
			for _, a := range ev.Event.Data.ServiceData.Data.Actions {
				n.Actions = append(n.Actions, a.Action)
			}
			ch <- n
		}
	}()
	return ch
}

// watchCalls reports, from now on, every service call Home Assistant starts for
// entityID: a test waits for it to know that a call is under way, not for a fixed time.
func watchCalls(t *testing.T, entityID string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		c.conn.CloseNow()
	})
	if _, err := c.command(ctx, map[string]any{"type": "subscribe_events", "event_type": "call_service"}); err != nil {
		t.Fatal(err)
	}
	ch := make(chan string, 16)
	go func() {
		for {
			m, err := c.read(ctx)
			if err != nil {
				return
			}
			var ev struct {
				Event struct {
					Data struct {
						Domain      string `json:"domain"`
						Service     string `json:"service"`
						ServiceData struct {
							EntityID any `json:"entity_id"`
						} `json:"service_data"`
					} `json:"data"`
				} `json:"event"`
			}
			raw, _ := json.Marshal(m)
			if json.Unmarshal(raw, &ev) != nil || !names(ev.Event.Data.ServiceData.EntityID, entityID) {
				continue
			}
			select {
			case ch <- ev.Event.Data.Domain + "." + ev.Event.Data.Service:
			default: // nobody waits for more
			}
		}
	}()
	return ch
}

// names reports whether a service call's entity_id (one ID or a list) holds entityID.
func names(v any, entityID string) bool {
	switch ids := v.(type) {
	case string:
		return ids == entityID
	case []any:
		for _, id := range ids {
			if id == entityID {
				return true
			}
		}
	}
	return false
}

// nextCall waits for the next service call watchCalls reports.
func nextCall(t *testing.T, ch <-chan string, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testwait.Long):
		t.Fatalf("no service call: %s", what)
	}
}

func nextNotification(t *testing.T, ch <-chan notification) notification {
	t.Helper()
	select {
	case n := <-ch:
		return n
	case <-time.After(30 * time.Second):
		t.Fatal("no notification")
		return notification{}
	}
}

// nextNotificationWhere returns the next notification that matches, skipping others
// (such as the checkpoint a gateway sends its approvers on its own).
func nextNotificationWhere(t *testing.T, ch <-chan notification, match func(notification) bool) notification {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case n := <-ch:
			if match(n) {
				return n
			}
		case <-deadline:
			t.Fatal("no matching notification")
			return notification{}
		}
	}
}

// answer fires mobile_app_notification_action as user, the way the companion app does:
// Home Assistant sets context.user_id to the user of the token.
func answer(t *testing.T, user, action string) {
	t.Helper()
	fire(t, user, "mobile_app_notification_action", map[string]string{"action": action})
}

// dismiss fires mobile_app_notification_cleared as user, the way the companion app on
// Android does when the notification with tag is swiped away.
func dismiss(t *testing.T, user, tag string) {
	t.Helper()
	fire(t, user, "mobile_app_notification_cleared", map[string]string{"tag": tag})
}

// fire fires the event with data as user.
func fire(t *testing.T, user, event string, data map[string]string) {
	t.Helper()
	body, _ := json.Marshal(data)
	req, _ := http.NewRequest(http.MethodPost, env.haURL+"/api/events/"+event, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+env.users[user].token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("firing %s as %s: status %d", event, user, resp.StatusCode)
	}
}
