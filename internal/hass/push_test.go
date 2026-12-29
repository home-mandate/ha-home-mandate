// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func phone() platform.Channel {
	return platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush, Address: "mobile_app_pixel_9", Binding: "dev-pixel"}
}

// registry is the device registry of a fake Home Assistant, which a test may change; the
// phone of phone() is in it.
type registry struct {
	mu       sync.Mutex
	devices  []Device
	services []string // notify services besides those of the phones
	fail     bool
	reads    int
	late     bool   // the phones' notify services are not registered yet
	state    string // of get_config; "" for RUNNING
	noConfig bool   // get_config fails
}

func withRegistry(f *fakeHA, devices ...Device) *registry {
	r := &registry{devices: append([]Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"})}, devices...)}
	f.handle("config/device_registry/list", func(fakeMsg) (any, *CommandError) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reads++
		if r.fail {
			return nil, &CommandError{Code: "unknown_error", Message: "registry"}
		}
		return slices.Clone(r.devices), nil
	})
	f.handle("get_config", func(fakeMsg) (any, *CommandError) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.noConfig {
			return nil, &CommandError{Code: "unknown_error", Message: "config"}
		}
		return map[string]any{"state": cmp.Or(r.state, "RUNNING")}, nil
	})
	// Home Assistant offers the notify service of every phone with push, as it derives it.
	f.handle("get_services", func(fakeMsg) (any, *CommandError) {
		r.mu.Lock()
		defer r.mu.Unlock()
		notify := map[string]any{}
		for _, d := range r.devices {
			if s := serviceOfName(d.Name); isPhone(d) && !r.late {
				notify[s] = map[string]any{}
			}
		}
		for _, s := range r.services {
			notify[s] = map[string]any{}
		}
		return map[string]any{"notify": notify}, nil
	})
	return r
}

func (r *registry) change(fn func(r *registry)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(r)
}

// A message goes to Home Assistant as the notification it was before the contract: every
// button requires unlocking, the key is the tag, the link both tap targets, sticky the
// string the app reads.
func TestPushSendsTheMessageAsNotification(t *testing.T) {
	f := newFakeHA(t)
	got := make(chan fakeMsg, 2)
	f.handle("call_service", func(m fakeMsg) (any, *CommandError) {
		got <- m
		return map[string]any{}, nil
	})
	withRegistry(f)
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	tag := "hm_request_00112233445566778899aabbccddeeff"
	m := platform.Message{Key: tag, Title: "Approval needed", Body: "Voice wants to unlock", Link: "/app/local_home_mandate", Sticky: true,
		Choices: []platform.Choice{{ID: "HM_APPROVE_00112233445566778899aabbccddeeff", Label: "Allow"},
			{ID: "HM_DENY_00112233445566778899aabbccddeeff", Label: "Deny", Destructive: true}}}
	if err := c.Push().Send(context.Background(), phone(), m); err != nil {
		t.Fatal(err)
	}
	sent := <-got
	want := map[string]any{"title": "Approval needed", "message": "Voice wants to unlock", "data": map[string]any{
		"actions": []any{
			map[string]any{"action": "HM_APPROVE_00112233445566778899aabbccddeeff", "title": "Allow", "authenticationRequired": true},
			map[string]any{"action": "HM_DENY_00112233445566778899aabbccddeeff", "title": "Deny", "authenticationRequired": true, "destructive": true},
		},
		"tag": tag, "url": "/app/local_home_mandate", "clickAction": "/app/local_home_mandate", "sticky": "true",
	}}
	if sent["domain"] != "notify" || sent["service"] != "mobile_app_pixel_9" || sent["target"] != nil || !reflect.DeepEqual(sent["service_data"], want) {
		t.Fatalf("sent = %v", sent)
	}
	if err := c.Push().Clear(context.Background(), phone(), tag); err != nil {
		t.Fatal(err)
	}
	clear := <-got
	if clear["service"] != "mobile_app_pixel_9" || !reflect.DeepEqual(clear["service_data"], map[string]any{"message": "clear_notification", "data": map[string]any{"tag": tag}}) {
		t.Errorf("clear = %v", clear)
	}
}

func TestPushRefuses(t *testing.T) {
	f := newFakeHA(t)
	withRegistry(f)
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	ok := platform.Message{Title: "t", Body: "m"}
	with := func(change func(ch *platform.Channel)) platform.Channel {
		ch := phone()
		change(&ch)
		return ch
	}
	for name, tc := range map[string]struct {
		ch platform.Channel
		m  platform.Message
	}{
		"another adapter":  {with(func(ch *platform.Channel) { ch.Adapter = "openhab" }), ok},
		"another kind":     {with(func(ch *platform.Channel) { ch.Kind = "mail" }), ok},
		"no address":       {with(func(ch *platform.Channel) { ch.Address = "" }), ok},
		"not mobile_app":   {with(func(ch *platform.Channel) { ch.Address = "telegram_family" }), ok},
		"all devices":      {with(func(ch *platform.Channel) { ch.Address = "notify" }), ok},
		"no body":          {phone(), platform.Message{Title: "t"}},
		"too many choices": {phone(), platform.Message{Body: "m", Choices: make([]platform.Choice, 4)}},
		"bad link":         {phone(), platform.Message{Body: "m", Link: "intent://x"}},
	} {
		if err := c.Push().Send(context.Background(), tc.ch, tc.m); !errors.Is(err, ErrCommandNotAllowed) {
			t.Errorf("Send %s: %v", name, err)
		}
		if tc.ch == phone() {
			continue
		}
		if err := c.Push().Clear(context.Background(), tc.ch, "hm_request_1"); !errors.Is(err, ErrCommandNotAllowed) {
			t.Errorf("Clear %s: %v", name, err)
		}
	}
	if err := c.Push().Clear(context.Background(), phone(), "a b"); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("Clear with a bad key: %v", err)
	}
	if n := f.count("call_service"); n != 0 {
		t.Errorf("%d calls reached Home Assistant", n)
	}
}

// Before every message and every clearing the adapter checks the bound phone in the device
// registry: it sends nothing to a channel without a phone, to a phone whose service has
// changed (not even to the new service), a service another phone may have now, or when
// the registry cannot be read. A change of the registry is read at once
// (device_registry_updated).
func TestPushChecksThePhoneBeforeEverySend(t *testing.T) {
	f := newFakeHA(t)
	calls := make(chan fakeMsg, 16)
	f.handle("call_service", func(m fakeMsg) (any, *CommandError) {
		calls <- m
		return map[string]any{}, nil
	})
	reg := withRegistry(f, app(Device{ID: "dev-mac", Name: "Mac"}))
	c, _ := startClient(t, testConfig(f.url()))
	if _, err := c.SubscribeEvents(context.Background(), "device_registry_updated", Required, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c)
	m := platform.Message{Title: "t", Body: "m", Key: "hm_request_1"}
	pixel := phone()
	service := func() string {
		t.Helper()
		select {
		case got := <-calls:
			return got["service"].(string)
		case <-time.After(5 * time.Second):
			t.Fatal("nothing sent")
			return ""
		}
	}
	nothingTo := func(what string, ch platform.Channel) {
		t.Helper()
		for _, send := range []func() error{
			func() error { return c.Push().Send(context.Background(), ch, m) },
			func() error { return c.Push().Clear(context.Background(), ch, "hm_request_1") },
		} {
			if err := send(); !errors.Is(err, platform.ErrUnreachableChannel) {
				t.Errorf("%s: %v", what, err)
			}
		}
		select {
		case got := <-calls:
			t.Errorf("%s: sent %v", what, got)
		default:
		}
	}
	nothing := func(what string) { t.Helper(); nothingTo(what, pixel) }
	changed := func(fn func(r *registry)) {
		t.Helper()
		reg.change(fn)
		before := c.phones.generation()
		f.pushEvent("device_registry_updated", map[string]any{"data": map[string]any{"action": "update", "device_id": "dev-pixel"}})
		eventually(t, "registry change seen", func() bool { return c.phones.generation() != before })
	}

	if err := c.Push().Send(context.Background(), pixel, m); err != nil {
		t.Fatal(err)
	}
	if got := service(); got != "mobile_app_pixel_9" {
		t.Errorf("sent to %s", got)
	}
	// Unbound: even with exactly one phone of the service nothing goes out.
	nothingTo("unbound", phoneOf("mobile_app_pixel_9"))
	// Renamed in the app: neither the stored nor the new service gets anything.
	changed(func(r *registry) { r.devices[0].Name = "Annas Pixel" })
	nothing("renamed")
	nothingTo("renamed, new service", bound("mobile_app_annas_pixel", "dev-mac"))
	changed(func(r *registry) { r.devices[0].Name = "Pixel 9" })
	if err := c.Push().Send(context.Background(), pixel, m); err != nil || service() != "mobile_app_pixel_9" {
		t.Errorf("named back: %v", err)
	}
	// A twin, another service, gone, switched off.
	changed(func(r *registry) { r.devices = append(r.devices, app(Device{ID: "dev-twin", Name: "Pixel-9"})) })
	nothing("twin")
	changed(func(r *registry) { r.devices = r.devices[:2]; r.devices[0].Name = "\u5f20 Pixel" })
	nothing("another character before the name")
	changed(func(r *registry) { r.devices = r.devices[1:] })
	nothing("removed")
	changed(func(r *registry) {
		r.devices = append(r.devices, app(Device{ID: "dev-pixel", Name: "Pixel 9", DisabledBy: "user"}))
	})
	nothing("disabled")
	// The registry cannot be read: nothing goes out.
	changed(func(r *registry) { r.devices[len(r.devices)-1].DisabledBy = ""; r.fail = true })
	nothing("registry unreadable")
	changed(func(r *registry) { r.fail = false })
	if err := c.Push().Send(context.Background(), pixel, m); err != nil || service() != "mobile_app_pixel_9" {
		t.Errorf("back: %v", err)
	}
	// Without a change the view is kept: one read for many messages.
	reads := 0
	reg.change(func(r *registry) { reads = r.reads })
	for range 3 {
		_ = c.Push().Send(context.Background(), pixel, m)
		service()
	}
	reg.change(func(r *registry) {
		if r.reads != reads {
			t.Errorf("%d registry reads for three messages", r.reads-reads)
		}
	})
}

// TESTING section 5 and S5-F7: the core's approval request in both languages
// (internal/approval/testdata/message_*.json, checked there against the core) becomes the
// notification Home Assistant got before the contract (testdata/notification_*.json).
func TestReferenceNotifications(t *testing.T) {
	for _, lang := range []string{"de", "en"} {
		raw, err := os.ReadFile(filepath.Join("..", "approval", "testdata", "message_"+lang+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var m platform.Message
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		got, _ := json.MarshalIndent(NotificationOf(m), "", "  ")
		want, err := os.ReadFile(filepath.Join("testdata", "notification_"+lang+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(want)) != string(got) {
			t.Errorf("%s:\n%s\nwant\n%s", lang, got, want)
		}
	}
}

func TestNotificationOfWithoutChoices(t *testing.T) {
	if n := NotificationOf(platform.Message{Title: "t", Body: "m"}); !reflect.DeepEqual(n, Notification{Title: "t", Message: "m"}) {
		t.Errorf("NotificationOf = %+v", n)
	}
}

func event(data, user string) Event {
	return Event{EventType: EventMobileAppNotificationAction, Data: json.RawMessage(data), Context: EventContext{UserID: user}}
}

func TestReadAnswer(t *testing.T) {
	for _, tc := range []struct {
		data, user string
		want       platform.Answer
		ok         bool
	}{
		{`{"action":"HM_APPROVE_00ff"}`, "u1", platform.Answer{Adapter: AdapterName, User: "u1", Choice: "HM_APPROVE_00ff"}, true},
		{`{"action":"HM_DENY_00ff","tag":"x"}`, "", platform.Answer{Adapter: AdapterName, Choice: "HM_DENY_00ff"}, true},
		{`{}`, "u1", platform.Answer{Adapter: AdapterName, User: "u1"}, true},
		{`null`, "u1", platform.Answer{Adapter: AdapterName, User: "u1"}, true},
		{`[1]`, "u1", platform.Answer{}, false},
		{`{"action":1}`, "u1", platform.Answer{}, false},
		{``, "u1", platform.Answer{}, false},
	} {
		got, ok := ReadAnswer(event(tc.data, tc.user))
		if got != tc.want || ok != tc.ok {
			t.Errorf("ReadAnswer(%s, %q) = %+v, %v", tc.data, tc.user, got, ok)
		}
	}
}

func TestReadDismissal(t *testing.T) {
	for _, tc := range []struct {
		data, user string
		want       platform.Dismissal
		ok         bool
	}{
		{`{"tag":"hm_request_00ff"}`, "u1", platform.Dismissal{Adapter: AdapterName, User: "u1", Key: "hm_request_00ff"}, true},
		{`{"tag":"hm_request_00ff"}`, "", platform.Dismissal{Adapter: AdapterName, Key: "hm_request_00ff"}, true},
		{`{"tag":`, "u1", platform.Dismissal{}, false},
		{`{"tag":true}`, "u1", platform.Dismissal{}, false},
	} {
		got, ok := ReadDismissal(event(tc.data, tc.user))
		if got != tc.want || ok != tc.ok {
			t.Errorf("ReadDismissal(%s, %q) = %+v, %v", tc.data, tc.user, got, ok)
		}
	}
}

// inbox records what the handlers report.
type inbox struct {
	answers    []platform.Answer
	dismissals []platform.Dismissal
}

func (i *inbox) Answered(a platform.Answer)     { i.answers = append(i.answers, a) }
func (i *inbox) Dismissed(d platform.Dismissal) { i.dismissals = append(i.dismissals, d) }

func TestHandlersReportToTheInbox(t *testing.T) {
	in := &inbox{}
	Answers(in)(event(`{"action":"A"}`, "u1"))
	Answers(in)(event(`[`, "u1"))
	Dismissals(in)(event(`{"tag":"k"}`, "u2"))
	Dismissals(in)(event(`7`, "u2"))
	if !reflect.DeepEqual(in.answers, []platform.Answer{{Adapter: AdapterName, User: "u1", Choice: "A"}}) ||
		!reflect.DeepEqual(in.dismissals, []platform.Dismissal{{Adapter: AdapterName, User: "u2", Key: "k"}}) {
		t.Errorf("inbox = %+v, %+v", in.answers, in.dismissals)
	}
}

// FuzzAnswerEvent: whatever Home Assistant sends as a notification event, reading it never
// panics; an answer or a dismissal names this adapter, carries the event's user and nobody
// else (none without context.user_id), and the button or tag exactly as sent.
func FuzzAnswerEvent(f *testing.F) {
	for _, seed := range []struct{ data, user string }{
		{`{"action":"HM_APPROVE_00112233445566778899aabbccddeeff"}`, "1a2b3c4d5e6f708192a3b4c5d6e7f801"},
		{`{"action":"HM_CT_YES_00112233445566778899aabbccddeeff","tag":"hm_ct_00112233445566778899aabbccddeeff"}`, ""},
		{`{"tag":"hm_request_00112233445566778899aabbccddeeff"}`, "u"},
		{`{"action":null,"user_id":"forged"}`, ""},
		{`[`, "u"},
	} {
		f.Add([]byte(seed.data), seed.user)
	}
	f.Fuzz(func(t *testing.T, data []byte, user string) {
		e := Event{Data: json.RawMessage(data), Context: EventContext{UserID: user}}
		var action struct {
			Action string `json:"action"`
		}
		a, ok := ReadAnswer(e)
		switch {
		case ok != (json.Unmarshal(data, &action) == nil):
			t.Fatalf("answer read %v from %q", ok, data)
		case ok && (a.Adapter != AdapterName || a.User != user || a.Choice != action.Action):
			t.Fatalf("answer %+v from data %q, user %q", a, data, user)
		case !ok && a != (platform.Answer{}):
			t.Fatalf("no answer, but %+v", a)
		}
		var tag struct {
			Tag string `json:"tag"`
		}
		d, ok := ReadDismissal(e)
		switch {
		case ok != (json.Unmarshal(data, &tag) == nil):
			t.Fatalf("dismissal read %v from %q", ok, data)
		case ok && (d.Adapter != AdapterName || d.User != user || d.Key != tag.Tag):
			t.Fatalf("dismissal %+v from data %q, user %q", d, data, user)
		case !ok && d != (platform.Dismissal{}):
			t.Fatalf("no dismissal, but %+v", d)
		}
	})
}
