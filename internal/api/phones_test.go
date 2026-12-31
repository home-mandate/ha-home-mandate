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
// they were, the new ones come after; binding is the phone stored, also once it has another
// service or is gone, and left out while none is.
func TestApproverDeviceStates(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: phone("mobile_app_iphone_von_markus"), Critical: true},
		{Channel: phone("mobile_app_macbook_pro")}, {Channel: phone("mobile_app_old_phone")}}})
	got, before := storedDevices(t, h, adminID)
	if want := `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"ok","name":"iPhone von Markus","binding":"dev-iphone"},` +
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ok","name":"Arbeits-Mac \u003cb\u003e","binding":"dev-mac"},` +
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
	h.home.set(func(f *testHome) {
		f.renamePhone("dev-iphone", "Markus iPhone", "mobile_app_markus_iphone")
		f.addresses = append(f.addresses, "mobile_app_markus_iphone")
		f.addPhone("dev-mac-2", "MacBook-Pro", "mobile_app_macbook_pro")
	})
	h.freshPhones()
	got, after := storedDevices(t, h, adminID)
	if want := `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"changed","name":"Markus iPhone","binding":"dev-iphone"},` +
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ambiguous","name":"Arbeits-Mac \u003cb\u003e","blocked_by":"dev-mac-2","binding":"dev-mac"},` +
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null}]`; got != want {
		t.Errorf("devices\n%s\nwant\n%s", got, want)
	}
	if after != before {
		t.Error("the version changed without a change of the approvers")
	}
	// Removed.
	h.home.set(func(f *testHome) { f.removePhone("dev-iphone") })
	h.freshPhones()
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"missing","name":null,"binding":"dev-iphone"},`+
		`{"service":"mobile_app_macbook_pro","critical":false,"state":"ambiguous","name":"Arbeits-Mac \u003cb\u003e","blocked_by":"dev-mac-2","binding":"dev-mac"},`+
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null}]` {
		t.Errorf("removed: %s", got)
	}
}

// A name beyond the contract's bounds is not shown (null); the device, its state and its
// binding are. One within them is shown as it is.
func TestApproverDeviceNameWithinTheContract(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: boundPhone("mobile_app_pixel_9", "dev-pixel")}}})
	longest := strings.Repeat("n", platform.MaxNameBytes)
	for name, want := range map[string]string{"Pixel": `"Pixel"`, longest: `"` + longest + `"`, longest + "n": "null", "Pixel \xff": "null", "": "null"} {
		h.approvers.SetResolver(phone("mobile_app_pixel_9").Adapter, func(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
			return []platform.ChannelStatus{{Channel: chs[0], State: platform.ChannelChanged, Name: name}}, nil
		}, nil)
		if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_pixel_9","critical":false,"state":"changed","name":`+want+`,"binding":"dev-pixel"}]` {
			t.Errorf("name of %d bytes: %.200s", len(name), got)
		}
	}
}

// A phone renamed in its app is chosen again in one change: the device under its old
// service is left out, the candidate with the stored binding named. Before that the
// phone cannot be stored a second time.
func TestAChangedPhoneIsChosenAgainInOneChange(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: boundPhone("mobile_app_iphone_von_markus", "dev-iphone"), Critical: true},
		{Channel: boundPhone("mobile_app_macbook_pro", "dev-mac")}}})
	h.home.set(func(f *testHome) {
		f.renamePhone("dev-iphone", "Markus iPhone", "mobile_app_markus_iphone")
		f.addresses = append(f.addresses, "mobile_app_markus_iphone")
	})
	h.freshPhones()
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	stored := list.Approvers[0].Devices[0]
	i := slices.IndexFunc(list.Candidates.Devices, func(c wireCandidateDevice) bool { return c.Binding == stored.Binding })
	if stored.State != "changed" || i < 0 || list.Candidates.Devices[i].Service != "mobile_app_markus_iphone" {
		t.Fatalf("stored %+v, candidates %+v", stored, list.Candidates.Devices)
	}
	body := putBody([]map[string]any{choose(list.Candidates.Devices[i].Service, true, stored.Binding), dev("mobile_app_macbook_pro", false)}, false, false, nil)
	body["base_version"] = list.Version
	h.ok(http.MethodPut, "/api/approvers/"+adminID, body, &list)
	if got, _ := json.Marshal(list.Approvers[0].Devices); string(got) != `[{"service":"mobile_app_macbook_pro","critical":false,"state":"ok","name":"Arbeits-Mac \u003cb\u003e","binding":"dev-mac"},`+
		`{"service":"mobile_app_markus_iphone","critical":true,"state":"ok","name":"Markus iPhone","binding":"dev-iphone"}]` {
		t.Errorf("devices %s", got)
	}
}

// A phone renamed to the name of one that is gone takes both places in one change: the
// person's device under its old service is left out, and the one of the gone phone, which
// has the new service, is replaced. While that one is not gone, it is a conflict.
func TestAPhoneRenamedToTheNameOfAGoneOneTakesBothPlaces(t *testing.T) {
	for _, gone := range []bool{true, false} {
		h := newHarness(t)
		h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: boundPhone("mobile_app_iphone_von_markus", "dev-iphone")},
			{Channel: boundPhone("mobile_app_macbook_pro", "dev-mac"), Critical: true}}})
		h.home.set(func(f *testHome) {
			if gone {
				f.removePhone("dev-iphone")
			}
			f.renamePhone("dev-mac", "Arbeits-Mac <b>", "mobile_app_iphone_von_markus")
		})
		h.freshPhones()
		var list wireApproverList
		h.ok(http.MethodGet, "/api/approvers", nil, &list)
		if states := []string{list.Approvers[0].Devices[0].State, list.Approvers[0].Devices[1].State}; gone && !slices.Equal(states, []string{"missing", "changed"}) {
			t.Fatalf("states %v", states)
		}
		body := putBody([]map[string]any{choose("mobile_app_iphone_von_markus", true, "dev-mac")}, false, false, nil)
		body["base_version"] = list.Version
		if !gone {
			if r := h.do(http.MethodPut, "/api/approvers/"+adminID, body); r.code != http.StatusConflict {
				t.Errorf("both phones there: %d %s", r.code, r.body)
			}
			continue
		}
		h.ok(http.MethodPut, "/api/approvers/"+adminID, body, &list)
		if got, _ := json.Marshal(list.Approvers[0].Devices); string(got) != `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"ok","name":"Arbeits-Mac \u003cb\u003e","binding":"dev-mac"}]` {
			t.Errorf("devices %s", got)
		}
	}
}

// choose is a device of a change that names its phone, the binding of its candidate.
func choose(service string, critical bool, binding string) map[string]any {
	d := dev(service, critical)
	d["binding"] = binding
	return d
}

// A device added takes the binding of its candidate; a candidate that cannot be chosen
// (ambiguous, no device) is refused unless the person has it already, which keeps it as
// stored. A phone chosen by its binding replaces the stored one of its service if that
// one is missing, changed or waits for a choice (a replacement phone of the same name);
// otherwise, e.g. while it cannot be checked, it is a conflict, and so is a binding that
// is not the candidate's. A replaced binding is logged. One phone is not stored twice for
// a person.
func TestPutApproverBindsTheCandidate(t *testing.T) {
	h := newHarness(t)
	h.home.set(func(f *testHome) { f.addPhone("dev-mac-2", "MacBook Pro", "mobile_app_macbook_pro") })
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
	h.home.set(func(f *testHome) {
		f.renamePhone("dev-pixel", "Annas Pixel", "mobile_app_annas_pixel")
		f.addresses = append(f.addresses, "mobile_app_annas_pixel")
	})
	h.freshPhones()
	if r := put(annaID, dev("mobile_app_pixel_9", true), dev("mobile_app_annas_pixel", true)); r.errCode() != codeInvalidInput || r.field() != "/devices" {
		t.Errorf("one phone twice: %d %s", r.code, r.body)
	}
	// Another phone has the Pixel's old service now. While the stored device cannot be
	// checked, choosing it is a conflict; once it shows changed, the new phone replaces it.
	h.home.set(func(f *testHome) { f.addPhone("dev-pixel-new", "Pixel 9", "mobile_app_pixel_9") })
	h.freshPhones()
	h.failResolve()
	if r := put(annaID, choose("mobile_app_pixel_9", true, "dev-pixel-new")); r.errCode() != codeConflict {
		t.Errorf("unknown: %d %s", r.code, r.body)
	}
	h.freshPhones()
	for name, d := range map[string]map[string]any{
		"another binding":       choose("mobile_app_pixel_9", true, "dev-pixel"),
		"an empty binding":      choose("mobile_app_pixel_9", true, ""),
		"an ambiguous one":      choose("mobile_app_macbook_pro", true, "dev-mac"),
		"no candidate any more": choose("mobile_app_gone", true, "dev-gone"),
	} {
		if r := put(annaID, d); r.errCode() != codeConflict {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	if strings.Contains(h.logs.String(), "another phone now") {
		t.Error("a replaced phone logged though none was")
	}
	if r := put(annaID, choose("mobile_app_pixel_9", true, "dev-pixel-new")); r.code != http.StatusOK {
		t.Fatalf("changed: %d %s", r.code, r.body)
	}
	if out := h.logs.String(); strings.Count(out, "another phone now") != 1 || !strings.Contains(out, "old_binding=dev-pixel new_binding=dev-pixel-new") {
		t.Errorf("log:\n%s", out)
	}
	if ch := channelOf(annaID, "mobile_app_pixel_9"); ch != boundPhone("mobile_app_pixel_9", "dev-pixel-new") {
		t.Errorf("replaced %+v", ch)
	}
	// Markus's iPhone is gone and a new one of the same name registered: it replaces it.
	h.home.set(func(f *testHome) { f.replacePhone("dev-iphone", "dev-iphone-2") })
	h.freshPhones()
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":true,"state":"missing","name":null,"binding":"dev-iphone"}]` {
		t.Errorf("gone: %s", got)
	}
	if r := put(adminID, choose("mobile_app_iphone_von_markus", true, "dev-iphone-2")); r.code != http.StatusOK {
		t.Fatalf("missing: %d %s", r.code, r.body)
	}
	if ch := channelOf(adminID, "mobile_app_iphone_von_markus"); ch != boundPhone("mobile_app_iphone_von_markus", "dev-iphone-2") {
		t.Errorf("replaced %+v", ch)
	}
	if out := h.logs.String(); !strings.Contains(out, "old_binding=dev-iphone new_binding=dev-iphone-2") {
		t.Errorf("an only device replaced, not logged:\n%s", out)
	}
	// The same for a phone renamed to a name whose service the platform does not offer.
	h.home.set(func(f *testHome) {
		f.renamePhone("dev-iphone-2", strings.Repeat("a", 60), "mobile_app_not_offered")
		f.addPhone("dev-iphone-3", "iPhone von Markus", "mobile_app_iphone_von_markus")
	})
	h.freshPhones()
	if r := put(adminID, choose("mobile_app_iphone_von_markus", true, "dev-iphone-3")); r.code != http.StatusOK {
		t.Fatalf("renamed beyond a service: %d %s", r.code, r.body)
	}
	if ch := channelOf(adminID, "mobile_app_iphone_von_markus"); ch != boundPhone("mobile_app_iphone_von_markus", "dev-iphone-3") {
		t.Errorf("replaced %+v", ch)
	}
	// A device that waits for a choice is bound once chosen.
	h.putApprover(approval.Approver{UserID: guestID, Devices: []approval.Device{{Channel: phone("mobile_app_kuchen_ipad"), NeedsChoice: true}}})
	if got, _ := storedDevices(t, h, guestID); got != `[{"service":"mobile_app_kuchen_ipad","critical":false,"state":"needs_choice","name":"Küchen-iPad"}]` {
		t.Errorf("waiting: %s", got)
	}
	if r := put(guestID, choose("mobile_app_kuchen_ipad", false, "dev-ipad")); r.code != http.StatusOK {
		t.Fatalf("needs choice: %d %s", r.code, r.body)
	}
	if ch := channelOf(guestID, "mobile_app_kuchen_ipad"); ch != boundPhone("mobile_app_kuchen_ipad", "dev-ipad") {
		t.Errorf("chosen %+v", ch)
	}
}

// updateLikeTheUI is the change the web interface makes of a person as the list has them
// (web/src/lib/settings/approvers.ts updateOf): the service and the switch of each
// device, nothing of its phone.
func updateLikeTheUI(ap wireApprover, version string) map[string]any {
	devices := make([]map[string]any, 0, len(ap.Devices))
	for _, d := range ap.Devices {
		devices = append(devices, dev(d.Service, d.Critical))
	}
	body := putBody(devices, ap.UI, ap.UICritical, ap.Language)
	body["base_version"] = version
	return body
}

// A change made from the server's own list is taken in every state of the devices and
// chooses no phone: each stays as it is stored, though another phone has its service now,
// the phone is gone, waits for a choice or cannot be checked. Fields that are no part of
// a change are still refused.
func TestChangeOfTheListKeepsThePhones(t *testing.T) {
	h := newHarness(t)
	iphone, mac := boundPhone("mobile_app_iphone_von_markus", "dev-iphone"), boundPhone("mobile_app_macbook_pro", "dev-mac")
	pixel, gone := boundPhone("mobile_app_pixel_9", "dev-pixel"), boundPhone("mobile_app_gone", "dev-gone")
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: iphone, Critical: true}, {Channel: mac}, {Channel: pixel},
		{Channel: gone}, {Channel: phone("mobile_app_kuchen_ipad"), NeedsChoice: true}}})
	h.home.set(func(f *testHome) {
		f.replacePhone("dev-iphone", "dev-iphone-2")
		f.addPhone("dev-mac-2", "MacBook Pro", "mobile_app_macbook_pro")
		f.replacePhone("dev-pixel", "dev-pixel-2")
	})
	h.freshPhones()
	want := map[string]approval.Device{iphone.Address: {Channel: iphone, Critical: true}, mac.Address: {Channel: mac}, pixel.Address: {Channel: pixel},
		gone.Address: {Channel: gone}, "mobile_app_kuchen_ipad": {Channel: phone("mobile_app_kuchen_ipad"), NeedsChoice: true}}
	change := func(what string, edit func(body map[string]any)) {
		t.Helper()
		var list wireApproverList
		h.ok(http.MethodGet, "/api/approvers", nil, &list)
		body := updateLikeTheUI(list.Approvers[0], list.Version)
		edit(body)
		if r := h.do(http.MethodPut, "/api/approvers/"+adminID, body); r.code != http.StatusOK {
			t.Fatalf("%s: %d %s", what, r.code, r.body)
		}
		stored, err := h.approvers.List(context.Background())
		if err != nil || len(stored[0].Devices) != len(want) {
			t.Fatalf("%s: %+v, %v", what, stored, err)
		}
		for _, d := range stored[0].Devices {
			if w := want[d.Channel.Address]; d.Channel != w.Channel || d.Critical != w.Critical || d.NeedsChoice != w.NeedsChoice {
				t.Errorf("%s: %+v, want %+v", what, d, w)
			}
		}
	}
	change("the language", func(b map[string]any) { b["language"] = "de" })
	change("a switch", func(b map[string]any) {
		for _, d := range b["devices"].([]map[string]any) {
			if d["service"] == iphone.Address {
				d["critical"] = false
			}
		}
		w := want[iphone.Address]
		w.Critical = false
		want[iphone.Address] = w
	})
	h.failResolve()
	change("while nothing can be checked", func(b map[string]any) { b["language"] = "en" })

	h.freshPhones()
	var raw struct {
		Approvers []struct {
			Devices []map[string]any `json:"devices"`
		} `json:"approvers"`
		Version string `json:"version"`
	}
	h.ok(http.MethodGet, "/api/approvers", nil, &raw)
	body := putBody(raw.Approvers[0].Devices, false, false, nil)
	body["base_version"] = raw.Version
	if r := h.do(http.MethodPut, "/api/approvers/"+adminID, body); r.code != http.StatusBadRequest {
		t.Errorf("fields of the list in a change: %d %s", r.code, r.body)
	}
}

// Without naming a phone, removing a device and adding it again chooses the phone that
// has its service now.
func TestRemovingAndAddingADeviceChoosesItsPhone(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: boundPhone("mobile_app_iphone_von_markus", "dev-iphone")},
		{Channel: boundPhone("mobile_app_macbook_pro", "dev-mac")}}})
	h.home.set(func(f *testHome) { f.replacePhone("dev-iphone", "dev-iphone-2") })
	h.freshPhones()
	for _, devices := range [][]map[string]any{
		{dev("mobile_app_macbook_pro", false)},
		{dev("mobile_app_macbook_pro", false), dev("mobile_app_iphone_von_markus", true)},
	} {
		var list wireApproverList
		h.ok(http.MethodGet, "/api/approvers", nil, &list)
		body := putBody(devices, false, false, nil)
		body["base_version"] = list.Version
		h.ok(http.MethodPut, "/api/approvers/"+adminID, body, nil)
	}
	stored, _ := h.approvers.List(context.Background())
	if d := stored[0].Devices[0]; d.Channel != boundPhone("mobile_app_iphone_von_markus", "dev-iphone-2") || d.State != platform.ChannelOK {
		t.Errorf("added again: %+v", d)
	}
}

// While the platform starts, a device without a phone is unknown and stays without a
// decision; once it has started the device is bound. After the start a service without a
// phone needs a choice for good.
func TestDevicesWaitForThePlatformToStart(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: phone("mobile_app_iphone_von_markus")},
		{Channel: phone("mobile_app_old_phone")}, {Channel: boundPhone("mobile_app_pixel_9", "dev-pixel")}}})
	h.home.set(func(f *testHome) { f.starting = true })
	h.freshPhones()
	before := len(h.logs.String())
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":false,"state":"unknown","name":null},`+
		`{"service":"mobile_app_old_phone","critical":false,"state":"unknown","name":null},{"service":"mobile_app_pixel_9","critical":false,"state":"unknown","name":"Pixel 9","binding":"dev-pixel"}]` {
		t.Errorf("starting: %s", got)
	}
	if out := h.logs.String()[before:]; strings.Contains(out, "level=WARN") {
		t.Errorf("warnings while starting:\n%s", out)
	}
	h.home.set(func(f *testHome) { f.starting = false })
	h.freshPhones()
	if got, _ := storedDevices(t, h, adminID); got != `[{"service":"mobile_app_iphone_von_markus","critical":false,"state":"ok","name":"iPhone von Markus","binding":"dev-iphone"},`+
		`{"service":"mobile_app_old_phone","critical":false,"state":"needs_choice","name":null},{"service":"mobile_app_pixel_9","critical":false,"state":"ok","name":"Pixel 9","binding":"dev-pixel"}]` {
		t.Errorf("started: %s", got)
	}
}

// The test notification tells for each stored device whether it went out, with what
// the adapter found behind it; if every device refused it, it is an error with the
// reason: none of them reaches its phone, or the delivery failed.
func TestTestNotificationTellsEachDevice(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, Devices: []approval.Device{{Channel: phone("mobile_app_iphone_von_markus"), Critical: true},
		{Channel: phone("mobile_app_old_phone")}}})
	h.home.set(func(f *testHome) {
		f.notifyErr = map[string]error{"mobile_app_old_phone": fmt.Errorf("%w: unbound", platform.ErrUnreachableChannel)}
	})
	r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil)
	if want := `{"devices":[{"service":"mobile_app_iphone_von_markus","state":"ok","sent":true},` +
		`{"service":"mobile_app_old_phone","state":"needs_choice","sent":false}]}` + "\n"; r.code != http.StatusOK || string(r.body) != want {
		t.Errorf("test = %d %s\nwant %s", r.code, r.body, want)
	}
	h.now.Add(testPeriodApprover)
	h.home.set(func(f *testHome) {
		f.notifyErr["mobile_app_iphone_von_markus"] = fmt.Errorf("%w: missing", platform.ErrUnreachableChannel)
	})
	if r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil); r.errCode() != codeUnavailable || r.reason() != "not_reachable" {
		t.Errorf("none reachable = %d %s", r.code, r.body)
	}
	h.now.Add(testPeriodApprover)
	h.home.set(func(f *testHome) { f.notifyErr["mobile_app_iphone_von_markus"] = errPlatform })
	if r := h.do(http.MethodPost, "/api/approvers/"+adminID+"/test", nil); r.errCode() != codeUnavailable || r.reason() != "delivery_failed" {
		t.Errorf("delivery failed = %d %s", r.code, r.body)
	}
}
