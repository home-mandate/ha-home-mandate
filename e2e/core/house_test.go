// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// houseView is what the control port of tools/fakegateway tells of the house (View there).
type houseView struct {
	States        map[string]platform.State `json:"states"`
	Calls         []house.Call              `json:"calls"`
	Notifications []house.Notification      `json:"notifications"`
	Rejected      []platform.Rejection      `json:"rejected"`
}

// wrong is what must never happen in a house, whatever a test does: the gateway refused
// something the house reported, or handed it a command the house did not take, as one that
// was sent before. A house lives as long as its gateway: every restart asks this of the old
// one, and the last test of the last one.
func (v houseView) wrong() error {
	var errs []error
	if len(v.Rejected) > 0 {
		errs = append(errs, fmt.Errorf("the gateway refused of the house: %+v", v.Rejected))
	}
	for _, c := range v.Calls {
		if !c.Sent {
			errs = append(errs, fmt.Errorf("a command the house did not take: %+v", c))
		}
	}
	return errors.Join(errs...)
}

// commandsTo are the actions the gateway told the house to carry out on device, in order. One
// that the house did not take is there as well, with the reason.
func (v houseView) commandsTo(device string) []string {
	actions := []string{}
	for _, c := range v.Calls {
		switch {
		case c.Command.Target.ID != device:
		case c.Sent:
			actions = append(actions, c.Command.Action)
		default:
			actions = append(actions, fmt.Sprintf("%s (%s: %s)", c.Command.Action, c.Outcome, c.Detail))
		}
	}
	return actions
}

var control = &http.Client{Timeout: testwait.Long}

// theHouse is the house now.
func theHouse(t *testing.T) houseView {
	t.Helper()
	res, err := control.Get("http://" + env.gw.control + "/house")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var v houseView
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// tell makes something happen in the house (tools/fakegateway/control.go).
func tell(t *testing.T, path string, body any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	res, err := control.Post("http://"+env.gw.control+path, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		why, _ := io.ReadAll(res.Body)
		t.Fatalf("%s %s = %d %s", path, data, res.StatusCode, why)
	}
}

type none struct{}

// press makes a choice of a notification, as user on their phone.
func press(t *testing.T, user, choice string) {
	t.Helper()
	tell(t, "/press", map[string]string{"user": user, "choice": choice})
}

// stateOf is the state of a device in the house, not as the gateway tells it.
func stateOf(t *testing.T, device string) string {
	t.Helper()
	return theHouse(t).States[device].Readings["state"].Value.Text
}

// commandsTo is that of the house now (houseView.commandsTo).
func commandsTo(t *testing.T, device string) []string {
	t.Helper()
	return theHouse(t).commandsTo(device)
}

// answerAnyway reports a choice as the phone of user that missed the restart of the gateway:
// the house does not ask whether the choice was ever shown.
func answerAnyway(t *testing.T, user, choice string) {
	t.Helper()
	tell(t, "/answer", map[string]string{"user": user, "choice": choice})
}

// expectUntouched fails unless device is in state and got no command after the first before.
// It is for after the request's end: a command goes out before the agent hears of its result.
func expectUntouched(t *testing.T, device, state string, before []string) {
	t.Helper()
	if now := stateOf(t, device); now != state {
		t.Errorf("%s went from %q to %q", device, state, now)
	}
	if now := commandsTo(t, device); !slices.Equal(now, before) {
		t.Errorf("commands to %s: %q, want none after %q", device, now, before)
	}
}

// expectNothingSent fails unless the house of a gateway that started again is as it was made:
// the lamp off and no command. No later event proves that none comes any more, so it gives
// one some time.
func expectNothingSent(t *testing.T, lamp string) {
	t.Helper()
	time.Sleep(testwait.Never)
	expectUntouched(t, lamp, "off", []string{})
}

// notified waits for a notification that match takes, as the phones show it.
func notified(t *testing.T, what string, match func(house.Notification) bool) house.Notification {
	t.Helper()
	var found house.Notification
	eventually(t, "the notification: "+what, func() bool {
		all := theHouse(t).Notifications
		i := slices.IndexFunc(all, func(n house.Notification) bool { return n.Shown && match(n) })
		if i >= 0 {
			found = all[i]
		}
		return i >= 0
	})
	for _, c := range found.Message.Choices {
		env.secrets.add(nonce(c.ID))
	}
	return found
}

// nonce is the secret part of a choice.
func nonce(choice string) string { return choice[strings.LastIndex(choice, "_")+1:] }

// The choices of a request for approval.
const (
	approve = "HM_APPROVE_"
	deny    = "HM_DENY_"
)

// request is a request for approval on the approver's phone.
type request struct {
	house.Notification
	approve, deny string // the choices
}

// onPhone tells whether the phone still asks for r.
func (v houseView) onPhone(r request) bool {
	return slices.ContainsFunc(v.Notifications, func(n house.Notification) bool {
		return n.Shown && n.Phone == r.Phone && n.Message.Key == r.Message.Key && len(n.Message.Choices) > 0
	})
}

// requestOf waits for the request of the agent named name on the approver's phone.
func requestOf(t *testing.T, name string) request {
	t.Helper()
	n := notified(t, "request of "+name, func(n house.Notification) bool {
		return n.Phone == house.PhoneOf(house.Approver) && n.Message.Title == "Approval needed: "+name
	})
	c := n.Message.Choices
	if len(c) != 2 || !strings.HasPrefix(c[0].ID, approve) || !strings.HasPrefix(c[1].ID, deny) {
		t.Fatalf("choices of the request = %+v", c)
	}
	return request{n, c[0].ID, c[1].ID}
}

// titled waits for a notification with the title on the approver's phone.
func titled(t *testing.T, title string) house.Notification {
	t.Helper()
	return notified(t, title, func(n house.Notification) bool {
		return n.Phone == house.PhoneOf(house.Approver) && strings.HasPrefix(n.Message.Title, title)
	})
}

// underWay waits until the house has carried out a command for device that it does not answer
// (fault hang).
func underWay(t *testing.T, device string, before int) {
	t.Helper()
	eventually(t, "the command to "+device, func() bool { return len(commandsTo(t, device)) > before })
}

// toggle is the action that changes a lamp in state.
func toggle(state string) string {
	if state == "on" {
		return "turn_off"
	}
	return "turn_on"
}

// shows waits until device has state in the house.
func shows(t *testing.T, device, state string) {
	t.Helper()
	eventually(t, device+" "+state, func() bool { return stateOf(t, device) == state })
}

// shortly is the limit for a result that does not wait for anyone.
const shortly = 10 * time.Second
