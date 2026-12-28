// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The candidates of the approvers' settings, byte for byte as before gateway step 5b moved
// their discovery into the adapter, but for the fields state and ambiguous that step 6c-1
// added at the end of each device (#297): people, devices with names, owners and the
// suggestion for critical requests, also when a person whose user is no candidate (Home-Mandate's own)
// tracks a device of someone else, when two people track one device (the later one counts),
// and with trackers that are no device or no string.
func TestApproverCandidatesUnchanged(t *testing.T) {
	h := newHarness(t)
	h.ha.set(func(f *fakeHA) {
		for i, st := range f.states {
			if st.EntityID == "person.hm" {
				f.states[i].Attributes["device_trackers"] = []any{"device_tracker.pixel", "device_tracker.gone", 7}
			}
			if st.EntityID == "person.gast" { // a later person tracking the Mac too: the last one counts
				f.states[i].Attributes["device_trackers"] = []any{"device_tracker.mac"}
			}
		}
	})
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	got, err := json.Marshal(list.Candidates)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"people":[{"user_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","name":"Gast","is_admin":false},{"user_id":"1a2b3c4d5e6f708192a3b4c5d6e7f809","name":"Anna","is_admin":true},{"user_id":"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c","name":"Markus M.","is_admin":true}],"devices":[{"service":"mobile_app_iphone_von_markus","name":"iPhone von Markus","suggest_critical":true,"owner_user_id":"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c","state":"ok","ambiguous":false,"binding":"dev-iphone"},{"service":"mobile_app_kuchen_ipad","name":"Küchen-iPad","suggest_critical":true,"owner_user_id":null,"state":"ok","ambiguous":false,"binding":"dev-ipad"},{"service":"mobile_app_macbook_pro","name":"Arbeits-Mac \u003cb\u003e","suggest_critical":false,"owner_user_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","state":"ok","ambiguous":false,"binding":"dev-mac"},{"service":"mobile_app_old_phone","name":"mobile_app_old_phone","suggest_critical":false,"owner_user_id":null,"state":"no_device","ambiguous":false},{"service":"mobile_app_pixel_9","name":"Pixel 9","suggest_critical":false,"owner_user_id":"1a2b3c4d5e6f708192a3b4c5d6e7f809","state":"ok","ambiguous":false,"binding":"dev-pixel"}]}`
	if string(got) != want {
		t.Errorf("candidates\n%s\nwant\n%s", got, want)
	}
}

// hostileChannels is an adapter that offers channels the contract refuses, names a user
// that is no person as owner and fails when told so.
type hostileChannels struct {
	err     error
	persons []string
}

func (h *hostileChannels) Channels(_ context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	for _, p := range household {
		if slices.Contains([]string{adminID, serviceID, "nobody"}, p.Subject) {
			h.persons = append(h.persons, p.Subject)
		}
	}
	push := func(address string) platform.Channel {
		return platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: address}
	}
	return []platform.ChannelCandidate{
		{Channel: push("anna@example"), Name: "Anna's watch", Owner: annaID},
		{Channel: push("bad address"), Name: "Bad"},
		{Channel: push("no-name")},
		{Channel: platform.Channel{Adapter: "other", Kind: "mail", Address: "x"}, Name: "Mail"},
		{Channel: push("ownerless"), Name: "Someone's", Owner: serviceID},
		{Channel: push("refused"), Name: "Refused"},
		{Channel: push("long-name"), Name: strings.Repeat("n", platform.MaxNameBytes+1), Owner: annaID},
		{Channel: push("bad-owner"), Name: "Bad owner", Owner: "an na"},
		{Channel: push("twin"), Name: "Twin of other"},
		{Channel: platform.Channel{Adapter: "third", Kind: platform.ChannelPush, Address: "twin"}, Name: "Twin of third"},
		{Channel: push("double"), Name: "Double"},
		{Channel: push("double"), Name: "Double"},
	}, h.err
}

func (*hostileChannels) Resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		out[i] = platform.ChannelStatus{Channel: ch, State: platform.ChannelOK}
	}
	return out, nil
}

func (*hostileChannels) CheckChannel(ch platform.Channel) error {
	if ch.Adapter != "other" && ch.Adapter != "third" || ch.Address == "refused" {
		return fmt.Errorf("%w: refused by its adapter", platform.ErrInvalidChannel)
	}
	return platform.CheckChannel(ch)
}

// The API takes the candidates from the adapter's channel directory: it tells the adapter
// who counts as a person, leaves out a channel the contract refuses, shows the address
// for a name it refuses and no owner for an owner it refuses or who is no person, and
// maps a failing directory to unavailable. A device saved is the candidate's channel; an
// address offered for two channels is ambiguous and refused.
func TestApproverCandidatesFromTheDirectory(t *testing.T) {
	h := newHarness(t)
	dir := &hostileChannels{}
	h.channels = dir
	h.approvers = approval.NewApprovers(h.st.DB(), h.log, map[string]approval.ChannelCheck{"other": dir.CheckChannel, "third": dir.CheckChannel}, h.persons)
	h.build()
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	got, _ := json.Marshal(list.Candidates.Devices)
	if want := `[{"service":"anna@example","name":"Anna's watch","suggest_critical":false,"owner_user_id":"` + annaID + `","state":"ok","ambiguous":false},` +
		`{"service":"no-name","name":"no-name","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"ownerless","name":"Someone's","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"refused","name":"Refused","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"long-name","name":"long-name","suggest_critical":false,"owner_user_id":"` + annaID + `","state":"ok","ambiguous":false},` +
		`{"service":"bad-owner","name":"Bad owner","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"twin","name":"Twin of other","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"twin","name":"Twin of third","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"double","name":"Double","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false},` +
		`{"service":"double","name":"Double","suggest_critical":false,"owner_user_id":null,"state":"ok","ambiguous":false}]`; string(got) != want {
		t.Errorf("devices %s, want %s", got, want)
	}
	if want := []string{adminID}; !slices.Equal(dir.persons, want) {
		t.Errorf("persons %q, want %q", dir.persons, want)
	}
	h.ok(http.MethodPut, "/api/approvers/"+annaID, map[string]any{"devices": []map[string]any{dev("anna@example", true)}, "ui": false,
		"ui_critical": false, "language": nil, "base_version": list.Version}, &list)
	stored, err := h.approvers.List(context.Background())
	if err != nil || len(stored) != 1 || !slices.Equal(stored[0].Devices, []approval.Device{{Channel: platform.Channel{Adapter: "other",
		Kind: platform.ChannelPush, Address: "anna@example"}, Critical: true}}) {
		t.Errorf("stored %+v, %v", stored, err)
	}
	// A device the adapter's check refuses is invalid input, and the log says why.
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	if r := h.do(http.MethodPut, "/api/approvers/"+annaID, map[string]any{"devices": []map[string]any{dev("refused", true)}, "ui": false,
		"ui_critical": false, "language": nil, "base_version": list.Version}); r.errCode() != codeInvalidInput {
		t.Errorf("refused device = %d %s", r.code, r.body)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "approver not stored") || !strings.Contains(logs, "refused by its adapter") {
		t.Errorf("log = %s", logs)
	}
	for _, want := range []string{`address=long-name field=name`, `address=bad-owner field=owner`, `address=no-name field=name`} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("log without %q: %s", want, h.logs.String())
		}
	}
	// The same address under two adapters: which one is meant cannot be told.
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	if r := h.do(http.MethodPut, "/api/approvers/"+annaID, map[string]any{"devices": []map[string]any{dev("twin", true)}, "ui": false,
		"ui_critical": false, "language": nil, "base_version": list.Version}); r.errCode() != codeInvalidInput {
		t.Errorf("ambiguous device = %d %s", r.code, r.body)
	}
	// The same channel offered twice is still one device.
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	h.ok(http.MethodPut, "/api/approvers/"+annaID, map[string]any{"devices": []map[string]any{dev("double", false)}, "ui": false,
		"ui_critical": false, "language": nil, "base_version": list.Version}, &list)
	dir.err = errHA
	if r := h.do(http.MethodGet, "/api/approvers", nil); r.errCode() != codeUnavailable {
		t.Errorf("directory down = %d", r.code)
	}
}

// An address offered first for one channel and later for another names neither.
func TestDeviceOfAnAddressOfTwoChannels(t *testing.T) {
	twin := func(adapter string) wireCandidateDevice {
		return wireCandidateDevice{Service: "twin", State: "ok", channel: platform.Channel{Adapter: adapter, Kind: platform.ChannelPush, Address: "twin"}}
	}
	if d, err := deviceOf(wireApproverDevice{Service: "twin"}, []wireCandidateDevice{twin("other"), twin("third")}, nil); err == nil {
		t.Errorf("deviceOf = %+v", d)
	}
	if d, err := deviceOf(wireApproverDevice{Service: "twin"}, []wireCandidateDevice{twin("other"), twin("other")}, nil); err != nil || d.Channel.Adapter != "other" {
		t.Errorf("one channel twice: %+v, %v", d, err)
	}
}

// One list of candidates reads the household once (gateway step 6a): the people and the
// owners of the devices come from one get_states.
func TestCandidatesReadTheStatesOnce(t *testing.T) {
	h := newHarness(t)
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	h.ha.set(func(f *fakeHA) { f.stateCalls = 0 })
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	h.ha.set(func(f *fakeHA) {
		if f.stateCalls != 1 {
			t.Errorf("get_states %d times for one list of candidates", f.stateCalls)
		}
	})
	if len(list.Candidates.People) != 3 || list.Candidates.Devices[0].OwnerUserID == nil {
		t.Errorf("candidates = %+v", list.Candidates)
	}
}

// A person the contract refuses (a user ID of another form) is left out; a name beyond the
// limit is left out, not the person, who falls back to the account's name. Both are
// logged by the field, not by the untrusted value.
func TestInvalidPeopleOfTheAdapterAreLeftOut(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("n", platform.MaxNameBytes+1)
	h.ha.set(func(f *fakeHA) {
		bad := f.users[1] // an active administrator, as Anna
		bad.ID = "an na"
		f.users = append(f.users, bad)
		f.states = append(f.states,
			hassPerson("person.bad", "an na", "Bad"),
			hassPerson("person.long", guestID, long))
	})
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	got, err := json.Marshal(list.Candidates.People)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"user_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","name":"Gast","is_admin":false},{"user_id":"0f1e2d3c4b5a69788796a5b4c3d2e1f0","name":"Gast","is_admin":false},{"user_id":"1a2b3c4d5e6f708192a3b4c5d6e7f809","name":"Anna","is_admin":true},{"user_id":"8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c","name":"Markus M.","is_admin":true}]`
	if string(got) != want {
		t.Errorf("people\n%s\nwant\n%s", got, want)
	}
	logs := h.logs.String()
	for _, line := range []string{
		`msg="person of the adapter left out" field=subject admin=true`,
		`msg="person of the household left out" field=subject`,
		`msg="name of a person of the household left out" field=name subject=` + guestID,
	} {
		if !strings.Contains(logs, line) {
			t.Errorf("log without %s: %s", line, logs)
		}
	}
	if strings.Contains(logs, "an na") || strings.Contains(logs, long) {
		t.Errorf("untrusted values logged: %s", logs)
	}
}

// Without an answer to who the household is, the candidates are unavailable (fail
// closed), while the administrator check still answers from memory.
func TestCandidatesFailClosed(t *testing.T) {
	h := newHarness(t)
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	var users int
	h.ha.set(func(f *fakeHA) { f.err = errHA; users = f.userCalls })
	if r := h.do(http.MethodGet, "/api/approvers", nil); r.errCode() != codeUnavailable {
		t.Errorf("household down = %d %s", r.code, r.body)
	}
	// What failed is the household, not the administrator check: the list of people was
	// not read again, and an administrator's endpoint that needs no household answers.
	h.ha.set(func(f *fakeHA) {
		if f.userCalls != users {
			t.Errorf("config/auth/list read %d times more", f.userCalls-users)
		}
	})
	if r := h.do(http.MethodGet, "/api/settings", nil); r.code != http.StatusOK {
		t.Errorf("settings while the household is down = %d %s", r.code, r.body)
	}
}
