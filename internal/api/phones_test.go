// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// storedDevices are the devices of user as the approvers list of the API shows them.
func storedDevices(t *testing.T, h *harness, user string) (string, string) {
	t.Helper()
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	for _, ap := range list.Approvers {
		if ap.UserID == user {
			data, _ := json.Marshal(ap.Devices)
			return string(data), list.Version
		}
	}
	t.Fatalf("no approver %s", user)
	return "", ""
}

// Each stored device shows what is behind it now (#297): ok with the phone's name; a
// service of no phone at the first resolution waits for an administrator's choice
// (needs_choice); a phone renamed in the app is changed, under its stored service and
// with its new name; a service another phone may have now is ambiguous, with the registry
// ID of that phone (blocked_by); a phone removed is missing. The fields of before stay as
// they were, the new ones come after.
func TestApproverDeviceStates(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: phone("mobile_app_iphone_von_markus"), Critical: true},
		{Channel: phone("mobile_app_macbook_pro")}, {Channel: phone("mobile_app_old_phone")}}})
	got, before := storedDevices(t, h, adminID)
	if want := `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"ok","name":"iPhone von Markus"},` +
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ok","name":"Arbeits-Mac \u003cb\u003e"},` +
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null}]`; got != want {
		t.Errorf("devices\n%s\nwant\n%s", got, want)
	}
	// Bound at the first resolution (F5): the version stays.
	stored, _ := h.approvers.List(context.Background())
	if b := stored[0].Devices[0].Channel.Binding; b != "dev-iphone" {
		t.Errorf("binding %q", b)
	}
	if _, v := storedDevices(t, h, adminID); v != before {
		t.Error("binding changed the version")
	}
	// Renamed in the app (F3), a twin of the Mac, the old phone still waits.
	h.ha.set(func(f *fakeHA) {
		f.devices[0].Name = "Markus iPhone"
		f.services = append(f.services, "mobile_app_markus_iphone")
		f.addPhone("dev-mac-2", "MacBook-Pro")
	})
	h.freshPhones()
	got, after := storedDevices(t, h, adminID)
	if want := `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"changed","name":"Markus iPhone"},` +
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ambiguous","name":"Arbeits-Mac \u003cb\u003e","blocked_by":"dev-mac-2"},` +
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null}]`; got != want {
		t.Errorf("devices\n%s\nwant\n%s", got, want)
	}
	if after != before {
		t.Error("the version changed without a change of the approvers")
	}
	// Removed.
	h.ha.set(func(f *fakeHA) { f.devices = f.devices[1:] })
	h.freshPhones()
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"missing","name":null},`+
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ambiguous","name":"Arbeits-Mac \u003cb\u003e","blocked_by":"dev-mac-2"},`+
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null}]` {
		t.Errorf("removed: %s", got)
	}
}

// A device saved takes the binding of its candidate; a candidate that cannot be chosen
// (ambiguous, no device) is refused unless the person has it already, which keeps it as
// stored. A candidate bound to another phone than the stored device replaces it if that
// device is missing, changed or waits for a choice (a replacement phone of the same
// name); otherwise, e.g. while it cannot be checked, it is a conflict. One phone is not
// stored twice for a person.
func TestPutApproverBindsTheCandidate(t *testing.T) {
	h := newHarness(t)
	h.ha.set(func(f *fakeHA) { f.addPhone("dev-mac-2", "MacBook Pro") })
	h.putApprover(approval.Approver{UserID: annaID, Devices: []approval.Device{{Channel: boundPhone("mobile_app_macbook_pro", "dev-mac"), Critical: true}}})
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	cand := map[string]wireCandidateDevice{}
	for _, d := range list.Candidates.Devices {
		cand[d.Service] = d
	}
	if c := cand["mobile_app_macbook_pro"]; !c.Ambiguous || c.State != "ambiguous" || c.Name != "mobile_app_macbook_pro" || c.OwnerUserID != nil || c.SuggestCritical {
		t.Errorf("ambiguous candidate %+v", c)
	}
	put := func(user string, devices ...map[string]any) result {
		t.Helper()
		h.ok(http.MethodGet, "/api/approvers", nil, &list)
		body := putBody(devices, false, false, nil)
		body["base_version"] = list.Version
		return h.do(http.MethodPut, "/api/approvers/"+user, body)
	}
	if r := put(adminID, dev("mobile_app_iphone_von_markus", true)); r.code != http.StatusOK {
		t.Fatalf("put %d %s", r.code, r.body)
	}
	channelOf := func(user, service string) platform.Channel {
		t.Helper()
		stored, _ := h.approvers.List(context.Background())
		for _, ap := range stored {
			for _, d := range ap.Devices {
				if ap.UserID == user && d.Channel.Address == service {
					return d.Channel
				}
			}
		}
		return platform.Channel{}
	}
	if ch := channelOf(adminID, "mobile_app_iphone_von_markus"); ch != boundPhone("mobile_app_iphone_von_markus", "dev-iphone") {
		t.Errorf("stored %+v", ch)
	}
	for name, devices := range map[string][]map[string]any{
		"ambiguous": {dev("mobile_app_iphone_von_markus", true), dev("mobile_app_macbook_pro", false)},
		"no device": {dev("mobile_app_old_phone", false)},
	} {
		if r := put(adminID, devices...); r.errCode() != codeInvalidInput || r.field() != "/devices" {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	// Anna has the Mac already: she keeps it as stored while she changes her other devices.
	if r := put(annaID, dev("mobile_app_macbook_pro", false), dev("mobile_app_pixel_9", true)); r.code != http.StatusOK {
		t.Fatalf("keep: %d %s", r.code, r.body)
	}
	if mac, pixel := channelOf(annaID, "mobile_app_macbook_pro"), channelOf(annaID, "mobile_app_pixel_9"); mac != boundPhone("mobile_app_macbook_pro", "dev-mac") ||
		pixel != boundPhone("mobile_app_pixel_9", "dev-pixel") {
		t.Errorf("anna %+v %+v", mac, pixel)
	}
	// Anna's Pixel is renamed in the app: kept as stored, it cannot be stored twice under
	// its new service as well.
	h.ha.set(func(f *fakeHA) {
		f.devices[2].Name = "Annas Pixel"
		f.services = append(f.services, "mobile_app_annas_pixel")
	})
	h.freshPhones()
	if r := put(annaID, dev("mobile_app_pixel_9", true), dev("mobile_app_annas_pixel", true)); r.errCode() != codeInvalidInput || r.field() != "/devices" {
		t.Errorf("one phone twice: %d %s", r.code, r.body)
	}
	// Another phone has the Pixel's old service now. While the stored device cannot be
	// checked, choosing it is a conflict; once it shows changed, the new phone replaces it.
	h.ha.set(func(f *fakeHA) { f.addPhone("dev-pixel-new", "Pixel 9") })
	h.freshPhones()
	h.failResolve()
	if r := put(annaID, dev("mobile_app_pixel_9", true)); r.errCode() != codeConflict {
		t.Errorf("unknown: %d %s", r.code, r.body)
	}
	h.freshPhones()
	if r := put(annaID, dev("mobile_app_pixel_9", true)); r.code != http.StatusOK {
		t.Fatalf("changed: %d %s", r.code, r.body)
	}
	if ch := channelOf(annaID, "mobile_app_pixel_9"); ch != boundPhone("mobile_app_pixel_9", "dev-pixel-new") {
		t.Errorf("replaced %+v", ch)
	}
	// Markus's iPhone is gone and a new one of the same name registered: it replaces it.
	h.ha.set(func(f *fakeHA) { f.replacePhone("dev-iphone", "dev-iphone-2") })
	h.freshPhones()
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"missing","name":null}]` {
		t.Errorf("gone: %s", got)
	}
	if r := put(adminID, dev("mobile_app_iphone_von_markus", true)); r.code != http.StatusOK {
		t.Fatalf("missing: %d %s", r.code, r.body)
	}
	if ch := channelOf(adminID, "mobile_app_iphone_von_markus"); ch != boundPhone("mobile_app_iphone_von_markus", "dev-iphone-2") {
		t.Errorf("replaced %+v", ch)
	}
	// A device that waits for a choice is bound once chosen.
	h.putApprover(approval.Approver{UserID: guestID, Devices: []approval.Device{{Channel: phone("mobile_app_kuchen_ipad"), NeedsChoice: true}}})
	if got, _ := storedDevices(t, h, guestID); got != `[{"service":"mobile_app_kuchen_ipad","critical":false,"state":"needs_choice","name":"Küchen-iPad"}]` {
		t.Errorf("waiting: %s", got)
	}
	if r := put(guestID, dev("mobile_app_kuchen_ipad", false)); r.code != http.StatusOK {
		t.Fatalf("needs choice: %d %s", r.code, r.body)
	}
	if ch := channelOf(guestID, "mobile_app_kuchen_ipad"); ch != boundPhone("mobile_app_kuchen_ipad", "dev-ipad") {
		t.Errorf("chosen %+v", ch)
	}
}

// The test notification tells for each stored device whether it went out, with what
// the adapter found behind it; if every device refused it, it is an error with the
// reason: none of them reaches its phone, or the delivery failed.
func TestTestNotificationTellsEachDevice(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: phone("mobile_app_iphone_von_markus"), Critical: true},
		{Channel: phone("mobile_app_old_phone")}}})
	h.ha.set(func(f *fakeHA) {
		f.notifyErr = map[string]error{"mobile_app_old_phone": fmt.Errorf("%w: unbound", platform.ErrUnreachableChannel)}
	})
	r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil)
	if want := `{"devices":[{"service":"mobile_app_iphone_von_markus","state":"ok","sent":true},` +
		`{"service":"mobile_app_old_phone","state":"needs_choice","sent":false}]}` + "\n"; r.code != http.StatusOK || string(r.body) != want {
		t.Errorf("test = %d %s\nwant %s", r.code, r.body, want)
	}
	h.now.Add(testPeriodApprover)
	h.ha.set(func(f *fakeHA) {
		f.notifyErr["mobile_app_iphone_von_markus"] = fmt.Errorf("%w: missing", platform.ErrUnreachableChannel)
	})
	if r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil); r.errCode() != codeUnavailable || r.reason() != "not_reachable" {
		t.Errorf("none reachable = %d %s", r.code, r.body)
	}
	h.now.Add(testPeriodApprover)
	h.ha.set(func(f *fakeHA) { f.notifyErr["mobile_app_iphone_von_markus"] = errHA })
	if r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil); r.errCode() != codeUnavailable || r.reason() != "delivery_failed" {
		t.Errorf("delivery failed = %d %s", r.code, r.body)
	}
}
