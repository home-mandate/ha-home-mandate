// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The phones of the tests are registrations of the Companion App, as the app makes them
// (issue #297): POST /api/mobile_app/registrations with a push token and a push URL that
// points at the push relay stand-in (tools/pushserver). Home Assistant's mobile_app
// integration then offers notify.mobile_app_<name> and posts every notification for the
// phone to the stand-in, which keeps what the phone would show per push token.

// pushAlias is the push relay stand-in's name in the test network.
const pushAlias = "pushserver"

// phone is a registration of the Companion App in the test's Home Assistant.
type phone struct {
	appID     string // the device ID the app registers with
	pushToken string
	webhookID string // a secret of the phone: in memory only, and in env.secrets
}

// push is a notification as the push relay stand-in received it.
type push struct {
	Title   string   `json:"title"`
	Message string   `json:"message"`
	Tag     string   `json:"tag"`
	Actions []string `json:"actions"`
}

// startPushServer runs the push relay stand-in in the test network, where Home Assistant
// reaches it as pushAlias; the test reads the pushes on a port of this host.
func startPushServer() error {
	image, err := buildTool("pushserver")
	if err != nil {
		return err
	}
	env.push = "hm-e2e-push-" + env.id
	if _, err := run("run", "-d", "--name", env.push, "--network", env.network, "--network-alias", pushAlias,
		"-p", "127.0.0.1::8080", image, "-listen", ":8080"); err != nil {
		return err
	}
	env.teardown = append(env.teardown, func() { _, _ = run("rm", "-f", env.push) })
	addr, err := hostPort(env.push, "8080")
	if err != nil {
		return err
	}
	env.pushURL = "http://" + addr
	return waitHTTP(env.pushURL+"/pushes", time.Minute)
}

// registerApproverPhone registers the approvers' phone as admin-approver's, before the
// gateway starts.
func registerApproverPhone() error {
	p, err := registerPhone(env.users[adminApprover].token, approverPhoneName)
	if err != nil {
		return err
	}
	env.phone = p
	return waitNotifyService(approverDevice, true)
}

// registerPhone registers a phone named name with the token of its user, as the
// Companion App does on Android. A Home Assistant that is still starting answers 404 until
// the mobile_app integration is loaded: asked again, for a minute at most.
func registerPhone(token, name string) (*phone, error) {
	for end := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		p, status, err := tryRegisterPhone(token, name)
		if status != http.StatusNotFound || time.Now().After(end) {
			return p, err
		}
	}
}

// tryRegisterPhone sends the registration once and returns the answer's status, 0 for none.
func tryRegisterPhone(token, name string) (*phone, int, error) {
	p := &phone{appID: "e2e-" + randomHex(8), pushToken: "e2e-push-" + randomHex(8)}
	body, _ := json.Marshal(map[string]any{"app_id": "io.homeassistant.companion.android", "app_name": "Home Assistant",
		"app_version": "2026.9.0", "device_name": name, "device_id": p.appID, "manufacturer": "E2E", "model": "Test Phone",
		"os_name": "Android", "os_version": "16", "supports_encryption": false,
		"app_data": map[string]any{"push_token": p.pushToken, "push_url": "http://" + pushAlias + ":8080/push"}})
	req, _ := http.NewRequest(http.MethodPost, env.haURL+"/api/mobile_app/registrations", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var created struct {
		WebhookID string `json:"webhook_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.WebhookID == "" || resp.StatusCode != http.StatusCreated {
		return nil, resp.StatusCode, fmt.Errorf("registration of %q: status %d, %v", name, resp.StatusCode, err)
	}
	p.webhookID = created.WebhookID
	env.secrets = append(env.secrets, p.webhookID)
	return p, resp.StatusCode, nil
}

// testPhone registers a phone for one test, removed again at its end.
func testPhone(t *testing.T, name string) *phone {
	t.Helper()
	p, err := registerPhone(env.haToken, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if entry, _ := p.entry(t); entry != "" {
			removeEntry(t, entry)
		}
	})
	return p
}

// rename renames the phone in the app: its update_registration webhook, as the app sends
// it when its device name changes.
func (p *phone) rename(t *testing.T, name string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"type": "update_registration", "data": map[string]any{
		"app_version": "2026.9.0", "device_name": name, "manufacturer": "E2E", "model": "Test Phone", "os_version": "16"}})
	resp, err := httpClient().Post(env.haURL+"/api/webhook/"+p.webhookID, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(strings.ReplaceAll(err.Error(), p.webhookID, "[webhook]")) // the URL holds the secret
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update_registration: status %d", resp.StatusCode)
	}
}

// registryDevice is a device of the device registry as the test reads it.
type registryDevice struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	NameByUser    *string     `json:"name_by_user"`
	ConfigEntries []string    `json:"config_entries"`
	Identifiers   [][2]string `json:"identifiers"`
}

// device returns the phone's device in the registry; "" as its ID when there is none.
func (p *phone) device(t *testing.T) registryDevice {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.CloseNow()
	res, err := c.command(ctx, map[string]any{"type": "config/device_registry/list"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var devices []registryDevice
	if err := json.Unmarshal(raw, &devices); err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if slices.Contains(d.Identifiers, [2]string{"mobile_app", p.appID}) {
			return d
		}
	}
	return registryDevice{}
}

// entry returns the config entry of the phone's registration, "" when it is gone.
func (p *phone) entry(t *testing.T) (string, string) {
	t.Helper()
	d := p.device(t)
	if len(d.ConfigEntries) == 0 {
		return "", d.ID
	}
	return d.ConfigEntries[0], d.ID
}

// removeEntry removes a config entry of Home Assistant, as removing the app's
// integration in the UI does; the phone's device goes with it.
func removeEntry(t *testing.T, entry string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, env.haURL+"/api/config/config_entries/entry/"+entry, nil)
	req.Header.Set("Authorization", "Bearer "+env.haToken)
	resp, err := httpClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("removing config entry: status %d", resp.StatusCode)
	}
}

// waitNotifyService waits until Home Assistant offers notify.service, or no longer does.
func waitNotifyService(service string, present bool) error {
	deadline := time.Now().Add(time.Minute)
	for {
		req, _ := http.NewRequest(http.MethodGet, env.haURL+"/api/services", nil)
		req.Header.Set("Authorization", "Bearer "+env.haToken)
		resp, err := httpClient().Do(req)
		if err == nil {
			var domains []struct {
				Domain   string                     `json:"domain"`
				Services map[string]json.RawMessage `json:"services"`
			}
			err = json.NewDecoder(resp.Body).Decode(&domains)
			resp.Body.Close()
			found := false
			for _, d := range domains {
				if _, ok := d.Services[service]; ok && d.Domain == "notify" {
					found = true
				}
			}
			if err == nil && found == present {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("notify.%s present=%v: not so after a minute (%v)", service, !present, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// pushesTo returns the pushes the stand-in received for token so far.
func pushesTo(t *testing.T, token string) []push {
	t.Helper()
	resp, err := httpClient().Get(env.pushURL + "/pushes?token=" + token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out []push
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// phoneDevice is a device of an approver or a candidate as the UI's API shows it.
type phoneDevice struct {
	Service   string  `json:"service"`
	State     string  `json:"state"`
	Name      *string `json:"name"`
	Ambiguous bool    `json:"ambiguous"`
	Binding   string  `json:"binding"`
	Critical  bool    `json:"critical"`
}

// phonesInTheUI returns the stored devices of user and the candidate devices, as the
// UI's API shows them.
func phonesInTheUI(t *testing.T, ui *uiClient, user string) ([]phoneDevice, []phoneDevice) {
	t.Helper()
	var list struct {
		Approvers []struct {
			UserID  string        `json:"user_id"`
			Devices []phoneDevice `json:"devices"`
		} `json:"approvers"`
		Candidates struct {
			Devices []phoneDevice `json:"devices"`
		} `json:"candidates"`
	}
	ui.ok(http.MethodGet, "api/approvers", nil, &list)
	for _, ap := range list.Approvers {
		if ap.UserID == env.users[user].id {
			return ap.Devices, list.Candidates.Devices
		}
	}
	return nil, list.Candidates.Devices
}

// phoneApprover makes admin-other the approver of the phone services for the test.
func phoneApprover(t *testing.T, services string) {
	t.Helper()
	cli(t, "", "approver", "add", env.users[adminOther].id, services)
	t.Cleanup(func() { cli(t, "", "approver", "remove", env.users[adminOther].id) })
}

// phoneAgent admits an agent whose requests ask admin-other.
func phoneAgent(t *testing.T, name string) *sdk.ClientSession {
	t.Helper()
	s := session(t, agentWithApprover(t, name, env.users[adminOther].id))
	ready(t, s)
	return s
}

// phoneDoor is the door the phone tests ask to unlock (the voice mandate asks for it).
const phoneDoor = "lock.kitchen_door"

// askAndDeny has a new agent ask to unlock the door, waits for the notification on service and denies
// it from there; once the request is denied the notification is cleared on the phone.
// It returns the notification.
func askAndDeny(t *testing.T, agent string, notes <-chan notification, service string) notification {
	t.Helper()
	s := phoneAgent(t, agent) // an agent of its own: a denial makes an agent wait (cooldown)
	lockDoor(t)
	ch := callAsync(t, s, "perform_action", map[string]any{"entity_id": phoneDoor, "action": "unlock", "reason": "phone test"})
	var n notification
	var early *toolResult
	deadline := time.After(30 * time.Second)
	for n.Title == "" {
		select {
		case m := <-notes:
			if strings.HasPrefix(m.Title, "Approval needed") {
				n = m
			}
		case r := <-ch:
			if r.errText != "" || r.out["status"] != "pending" {
				t.Fatalf("no request on the phone: %v, %q", r.out, r.errText)
			}
			early, ch = &r, nil
		case <-deadline:
			t.Fatal("no request on the phone")
		}
	}
	env.secrets = append(env.secrets, strings.TrimPrefix(n.Actions[0], "HM_APPROVE_"))
	if n.Service != service {
		t.Errorf("sent to notify.%s, want notify.%s", n.Service, service)
	}
	answer(t, adminOther, n.Actions[1])
	r := toolResult{}
	if early != nil {
		r = *early
	} else {
		r = awaitResult(t, ch)
	}
	if r = settled(t, s, r); !strings.HasPrefix(r.errText, "denied") {
		t.Errorf("after the denial: %v, %q", r.out, r.errText)
	}
	nextNotificationWhere(t, notes, func(m notification) bool { return m.Tag == n.Tag && m.Message == "clear_notification" })
	return n
}

// askUnreachable has a new agent ask to unlock the door while admin-other's phone cannot be reached
// for certain: nothing goes out, the request does not succeed, and the gateway logs why.
func askUnreachable(t *testing.T, agent string, notes <-chan notification, service, reason string, p ...*phone) {
	t.Helper()
	s := phoneAgent(t, agent)
	lockDoor(t)
	before := map[string]int{}
	for _, ph := range p {
		before[ph.pushToken] = len(pushesTo(t, ph.pushToken))
	}
	r := settled(t, s, awaitResult(t, callAsync(t, s, "perform_action", map[string]any{"entity_id": phoneDoor, "action": "unlock", "reason": "phone test"})))
	if r.errText == "" || r.out["status"] == "executed" {
		t.Errorf("unreachable approver: %v, %q", r.out, r.errText)
	}
	noNotification(t, notes)
	for _, ph := range p {
		if n := len(pushesTo(t, ph.pushToken)); n != before[ph.pushToken] {
			t.Errorf("%d pushes reached a phone", n-before[ph.pushToken])
		}
	}
	if state := haState(t, phoneDoor); state != "locked" {
		t.Errorf("the door is %s", state)
	}
	if !hasLine(logsOf(env.hm), "nothing sent to the phone", service, reason) {
		t.Errorf("no warning for notify.%s (%s) in the gateway's log", service, reason)
	}
}

func lockDoor(t *testing.T) {
	t.Helper()
	haService(t, "lock", "lock", phoneDoor)
	eventually(t, "door locked", 15*time.Second, func() bool { return haState(t, phoneDoor) == "locked" })
}

// otherAdminIsAPerson makes admin-other a person of Home Assistant for the rest of the
// test: the settings offer persons only.
func otherAdminIsAPerson(t *testing.T, ui *uiClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.CloseNow()
	person, err := c.command(ctx, map[string]any{"type": "person/create", "name": "Other Admin", "user_id": env.users[adminOther].id})
	if err != nil {
		t.Fatalf("person: %v", err)
	}
	personID, _ := person.(map[string]any)["id"].(string)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := dialHA(ctx, env.haToken)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.conn.CloseNow()
		if _, err := c.command(ctx, map[string]any{"type": "person/delete", "person_id": personID}); err != nil {
			t.Errorf("removing the person: %v", err)
		}
	})
	eventually(t, "admin-other a person in the settings", time.Minute, func() bool {
		var people struct {
			Candidates struct {
				People []struct {
					UserID string `json:"user_id"`
				} `json:"people"`
			} `json:"candidates"`
		}
		ui.ok(http.MethodGet, "api/approvers", nil, &people)
		return slices.ContainsFunc(people.Candidates.People, func(p struct {
			UserID string `json:"user_id"`
		}) bool {
			return p.UserID == env.users[adminOther].id
		})
	})
}

// A phone renamed in the app gets nothing (F3): its stored device shows changed with the
// new name, no request goes to the old or the new service, and the gateway warns. Once an
// administrator chooses the phone again under its new service, the same phone receives
// the requests. A name the user gives the device in Home Assistant changes no service
// (name_by_user), and the phone still receives.
func TestPhoneRenamedInTheAppGetsNothingUntilChosenAgain(t *testing.T) {
	p := testPhone(t, "E2E Rename Phone")
	if err := waitNotifyService("mobile_app_e2e_rename_phone", true); err != nil {
		t.Fatal(err)
	}
	phoneApprover(t, "mobile_app_e2e_rename_phone")
	notes := watchNotifications(t)
	askAndDeny(t, "Phone rename", notes, "mobile_app_e2e_rename_phone") // binds the phone (F5)
	if got := pushesTo(t, p.pushToken); len(got) == 0 || got[0].Title != "Approval needed: Phone rename" || len(got[0].Actions) != 2 {
		t.Fatalf("pushes before the rename: %+v", got)
	}

	p.rename(t, "E2E Renamed Phone")
	if err := waitNotifyService("mobile_app_e2e_renamed_phone", true); err != nil {
		t.Fatal(err)
	}
	ui := uiLogin(t, adminApprover)
	eventually(t, "the renamed phone changed in the UI", time.Minute, func() bool {
		devices, _ := phonesInTheUI(t, ui, adminOther)
		return len(devices) == 1 && devices[0].Service == "mobile_app_e2e_rename_phone" && devices[0].State == "changed" &&
			devices[0].Name != nil && *devices[0].Name == "E2E Renamed Phone"
	})
	askUnreachable(t, "Phone renamed", notes, "mobile_app_e2e_rename_phone", "changed", p)
	if !hasLine(logsOf(env.hm), "another address now", "mobile_app_e2e_rename_phone", "mobile_app_e2e_renamed_phone") {
		t.Error("no warning of the rename in the gateway's log")
	}
	if list := cli(t, "", "approver", "list"); !strings.Contains(list, env.users[adminOther].id+"\tnotify.mobile_app_e2e_rename_phone\t") {
		t.Errorf("stored devices after the rename:\n%s", list)
	}

	// The administrator chooses the phone again under its new service, in the settings.
	otherAdminIsAPerson(t, ui)
	var list struct {
		Version string `json:"version"`
	}
	ui.ok(http.MethodGet, "api/approvers", nil, &list)
	ui.ok(http.MethodPut, "api/approvers/"+env.users[adminOther].id, map[string]any{"devices": []any{map[string]any{"service": "mobile_app_e2e_renamed_phone", "critical": true}},
		"ui": false, "ui_critical": false, "language": nil, "base_version": list.Version}, nil)
	pushed := len(pushesTo(t, p.pushToken))
	askAndDeny(t, "Phone chosen again", notes, "mobile_app_e2e_renamed_phone")
	if got := pushesTo(t, p.pushToken); len(got) <= pushed || !slices.ContainsFunc(got[pushed:], func(m push) bool { return strings.HasPrefix(m.Title, "Approval needed") }) {
		t.Errorf("the phone chosen again got no request: %+v", got[pushed:])
	}

	// A name given in Home Assistant: the service stays.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.CloseNow()
	if _, err := c.command(ctx, map[string]any{"type": "config/device_registry/update", "device_id": p.device(t).ID, "name_by_user": "Küchentelefon"}); err != nil {
		t.Fatal(err)
	}
	pushed = len(pushesTo(t, p.pushToken))
	askAndDeny(t, "Phone named in HA", notes, "mobile_app_e2e_renamed_phone")
	if got := pushesTo(t, p.pushToken); len(got) <= pushed {
		t.Error("the phone with a name given in Home Assistant got no request")
	}
	devices, _ := phonesInTheUI(t, ui, adminOther)
	if len(devices) != 1 || devices[0].Service != "mobile_app_e2e_renamed_phone" || devices[0].State != "ok" || devices[0].Name == nil || *devices[0].Name != "Küchentelefon" {
		t.Errorf("stored devices in the UI: %+v", devices)
	}
}

// A second phone registered under the same name has the same notify service, and Home
// Assistant would send to whichever registered last: nothing goes out (F4), the stored
// device is ambiguous, and so is the one candidate for both phones (F6). Once a phone is
// removed, a service without a phone is missing.
func TestPhoneTwinAndRemovedGetNothing(t *testing.T) {
	first := testPhone(t, "E2E Twin Phone")
	if err := waitNotifyService("mobile_app_e2e_twin_phone", true); err != nil {
		t.Fatal(err)
	}
	phoneApprover(t, "mobile_app_e2e_twin_phone")
	notes := watchNotifications(t)
	askAndDeny(t, "Phone twin", notes, "mobile_app_e2e_twin_phone") // binds the first phone (F5)

	second := testPhone(t, "E2E Twin Phone")
	eventually(t, "the twin in the registry", time.Minute, func() bool { return second.device(t).ID != "" })
	ui := uiLogin(t, adminApprover)
	eventually(t, "the twin ambiguous in the UI", time.Minute, func() bool {
		devices, candidates := phonesInTheUI(t, ui, adminOther)
		twins := 0
		for _, c := range candidates {
			if c.Service == "mobile_app_e2e_twin_phone" {
				twins++
				if !c.Ambiguous || c.State != "ambiguous" {
					return false
				}
			}
		}
		return twins == 1 && len(devices) == 1 && devices[0].State == "ambiguous"
	})
	askUnreachable(t, "Phone twins", notes, "mobile_app_e2e_twin_phone", "ambiguous", first, second)

	// The phone the approver had goes: its device is missing, even with the twin there.
	entry, _ := first.entry(t)
	removeEntry(t, entry)
	eventually(t, "the removed phone missing in the UI", time.Minute, func() bool {
		devices, _ := phonesInTheUI(t, ui, adminOther)
		return len(devices) == 1 && devices[0].State == "missing"
	})
	askUnreachable(t, "Phone removed", notes, "mobile_app_e2e_twin_phone", "missing", second)
}

// A phone stored by its service while Home Assistant is down is looked up only once Home
// Assistant has started again, though it answers before: the phone is bound then, without
// anything else happening, and gets the requests. It never waits for a choice.
func TestPhoneIsBoundOnceHomeAssistantHasStarted(t *testing.T) {
	p := testPhone(t, "E2E Start Phone")
	if err := waitNotifyService("mobile_app_e2e_start_phone", true); err != nil {
		t.Fatal(err)
	}
	if _, err := run("stop", "-t", "30", env.ha); err != nil {
		t.Fatal(err)
	}
	phoneApprover(t, "mobile_app_e2e_start_phone")
	startHAAgain(t)
	eventually(t, "the phone bound", 2*time.Minute, func() bool {
		return hasLine(logsOf(env.hm), "approver's device bound", "mobile_app_e2e_start_phone")
	})
	if state := haCoreState(t); state != "RUNNING" {
		t.Errorf("bound while Home Assistant's state is %q", state)
	}
	if hasLine(logsOf(env.hm), "an administrator must choose it", "mobile_app_e2e_start_phone") {
		t.Error("the phone waits for a choice")
	}
	ui := uiLogin(t, adminApprover)
	if devices, _ := phonesInTheUI(t, ui, adminOther); len(devices) != 1 || devices[0].State != "ok" {
		t.Errorf("stored devices in the UI: %+v", devices)
	}
	notes := watchNotifications(t)
	askAndDeny(t, "Phone after the start", notes, "mobile_app_e2e_start_phone")
	if got := pushesTo(t, p.pushToken); len(got) == 0 {
		t.Error("no request on the phone")
	}
}

// The settings in a real browser save an approver against the gateway: the notification
// language and a device's switch, in de and en (web/e2e-live/approvers.spec.ts). The
// phone stays the one it was.
func TestApproverSavedInTheBrowser(t *testing.T) {
	requirePlaywright(t)
	testPhone(t, "E2E Settings Phone")
	if err := waitNotifyService("mobile_app_e2e_settings_phone", true); err != nil {
		t.Fatal(err)
	}
	// Another person gets critical requests as well, so that switching them off asks nothing.
	cli(t, "", "approver", "add", env.users[adminApprover].id, approverDevice)
	phoneApprover(t, "mobile_app_e2e_settings_phone")
	ui := uiLogin(t, adminApprover)
	otherAdminIsAPerson(t, ui)
	ok := func() bool {
		devices, _ := phonesInTheUI(t, ui, adminOther)
		return len(devices) == 1 && devices[0].Service == "mobile_app_e2e_settings_phone" && devices[0].State == "ok"
	}
	eventually(t, "the phone bound", time.Minute, ok)
	playwright(t, "e2e-live/approvers.spec.ts", "HM_LIVE_PERSON=Other Admin")
	if !ok() {
		t.Error("the phone is another one after the changes")
	}
	if list := cli(t, "", "approver", "list"); !strings.Contains(list, env.users[adminOther].id+"\tnotify.mobile_app_e2e_settings_phone\ten\t") {
		t.Errorf("stored after the changes:\n%s", list)
	}
}

// A phone renamed in the app while the settings are open in a real browser, in de and en:
// they say so without a reload, "Use again" stores the phone under its new service with
// critical requests as before, and an approval request arrives on it
// (web/e2e-live/phone-again.spec.ts).
func TestPhoneUsedAgainInTheBrowser(t *testing.T) {
	requirePlaywright(t)
	p := testPhone(t, "E2E Again Phone")
	if err := waitNotifyService("mobile_app_e2e_again_phone", true); err != nil {
		t.Fatal(err)
	}
	phoneApprover(t, "mobile_app_e2e_again_phone")
	ui := uiLogin(t, adminApprover)
	otherAdminIsAPerson(t, ui)
	eventually(t, "the phone bound", time.Minute, func() bool {
		devices, _ := phonesInTheUI(t, ui, adminOther)
		return len(devices) == 1 && devices[0].State == "ok" && devices[0].Binding != ""
	})
	before, _ := phonesInTheUI(t, ui, adminOther)
	playwright(t, "e2e-live/phone-again.spec.ts", "HM_LIVE_PERSON=Other Admin", "HM_LIVE_WEBHOOK="+env.haURL+"/api/webhook/"+p.webhookID,
		"NODE_EXTRA_CA_CERTS="+filepath.Join(env.certs, "ca.pem"))
	// The browser tests rename and choose in de, then in en.
	devices, _ := phonesInTheUI(t, ui, adminOther)
	if len(devices) != 1 || devices[0].Service != "mobile_app_e2e_again_en" || devices[0].State != "ok" ||
		devices[0].Binding != before[0].Binding || devices[0].Critical != before[0].Critical {
		t.Fatalf("stored devices after the choice: %+v, before %+v", devices, before)
	}
	pushed := len(pushesTo(t, p.pushToken))
	askAndDeny(t, "Phone used again", watchNotifications(t), "mobile_app_e2e_again_en")
	if got := pushesTo(t, p.pushToken); !slices.ContainsFunc(got[pushed:], func(m push) bool { return m.Title == "Approval needed: Phone used again" }) {
		t.Errorf("no request on the phone used again: %+v", got[pushed:])
	}
}

// Home Assistant restarts while the settings are open in a real browser, in de and en: the
// device cannot be checked meanwhile, and is fine again afterwards without a reload
// (web/e2e-live/phone-restart.spec.ts). The test notification sent there is on the phone.
func TestSettingsRecoverFromARestartInTheBrowser(t *testing.T) {
	requirePlaywright(t)
	p := testPhone(t, "E2E Restart Phone")
	if err := waitNotifyService("mobile_app_e2e_restart_phone", true); err != nil {
		t.Fatal(err)
	}
	phoneApprover(t, "mobile_app_e2e_restart_phone")
	ui := uiLogin(t, adminApprover)
	otherAdminIsAPerson(t, ui)
	ok := func() bool {
		devices, _ := phonesInTheUI(t, ui, adminOther)
		return len(devices) == 1 && devices[0].State == "ok"
	}
	eventually(t, "the phone bound", time.Minute, ok)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		switch r.URL.Path {
		case "/stop":
			_, err = run("stop", "-t", "10", env.ha)
		case "/start":
			err = startStoppedHA()
		default:
			err = fmt.Errorf("no action %s", r.URL.Path)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer control.Close()
	playwright(t, "e2e-live/phone-restart.spec.ts", "HM_LIVE_PERSON=Other Admin", "HM_LIVE_CONTROL="+control.URL)
	if !ok() {
		t.Error("the phone is not reachable after the restarts")
	}
	if got := pushesTo(t, p.pushToken); len(got) != 1 {
		t.Errorf("pushes on the phone: %+v, want the test notification", got)
	}
}

// The service of a name with umlauts and accents is the one Home Assistant derives: the
// gateway offers the phone under the notify service Home Assistant registered for it.
func TestPhoneNameWithUmlautsAsHomeAssistant(t *testing.T) {
	const service = "mobile_app_kuchen_tablet_aero_s_phone"
	testPhone(t, "Küchen-Tablet Ærø's Phone")
	if err := waitNotifyService(service, true); err != nil {
		t.Fatal(err)
	}
	ui := uiLogin(t, adminApprover)
	eventually(t, "the phone as a candidate", time.Minute, func() bool {
		_, candidates := phonesInTheUI(t, ui, adminOther)
		return slices.ContainsFunc(candidates, func(c phoneDevice) bool {
			return c.Service == service && c.State == "ok" && c.Name != nil && *c.Name == "Küchen-Tablet Ærø's Phone"
		})
	})
}
