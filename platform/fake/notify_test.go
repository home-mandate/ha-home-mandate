// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func channel(adapter string) platform.Channel {
	return platform.Channel{Adapter: adapter, Kind: platform.ChannelPush, Address: "phone_1"}
}

func request() platform.Message {
	return platform.Message{Key: "k1", Title: "T", Body: "B", Choices: []platform.Choice{{ID: "YES_1", Label: "Yes"}, {ID: "NO_1", Label: "No", Destructive: true}}}
}

// inbox records answers and dismissals.
type inbox struct {
	mu         sync.Mutex
	answers    []platform.Answer
	dismissals []platform.Dismissal
}

func (i *inbox) Answered(a platform.Answer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.answers = append(i.answers, a)
}

func (i *inbox) Dismissed(d platform.Dismissal) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.dismissals = append(i.dismissals, d)
}

func TestNotifierRecordsWhatItDeliversAndReportsAnswers(t *testing.T) {
	n := &Notifier{}
	ctx := context.Background()
	if err := n.Send(ctx, channel(DefaultAdapter), request()); err != nil {
		t.Fatal(err)
	}
	if err := n.Clear(ctx, channel(DefaultAdapter), "k1"); err != nil {
		t.Fatal(err)
	}
	sent := n.Sent()
	if len(sent) != 1 || !reflect.DeepEqual(sent[0], Delivery{channel(DefaultAdapter), request()}) {
		t.Fatalf("sent = %+v", sent)
	}
	sent[0].Message.Choices[0].ID = "changed"
	if n.Sent()[0].Message.Choices[0].ID != "YES_1" {
		t.Error("Sent shares the choices with the caller")
	}
	if c := n.Cleared(); !reflect.DeepEqual(c, []Removal{{channel(DefaultAdapter), "k1"}}) {
		t.Errorf("cleared = %+v", c)
	}
	in := &inbox{}
	n.Press(InboxJSON(t, in), "u1", n.Sent()[0], 1)
	n.Dismiss(InboxJSON(t, in), "u1", n.Sent()[0])
	if !reflect.DeepEqual(in.answers, []platform.Answer{{Adapter: DefaultAdapter, User: "u1", Choice: "NO_1"}}) ||
		!reflect.DeepEqual(in.dismissals, []platform.Dismissal{{Adapter: DefaultAdapter, User: "u1", Key: "k1"}}) {
		t.Errorf("inbox = %+v, %+v", in.answers, in.dismissals)
	}
}

func TestNotifierRefuses(t *testing.T) {
	failure := errors.New("unreachable")
	n := &Notifier{Adapter: "other", Fail: func(ch platform.Channel) error {
		if ch.Address == "phone_2" {
			return failure
		}
		return nil
	}}
	ctx := context.Background()
	bad := request()
	bad.Body = ""
	broken := channel("other")
	broken.Address = "phone_2"
	for name, err := range map[string]error{
		"another adapter":   n.Send(ctx, channel(DefaultAdapter), request()),
		"invalid channel":   n.Send(ctx, platform.Channel{Adapter: "other"}, request()),
		"invalid message":   n.Send(ctx, channel("other"), bad),
		"failing device":    n.Send(ctx, broken, request()),
		"clear without key": n.Clear(ctx, channel("other"), ""),
		"clear a bad key":   n.Clear(ctx, channel("other"), "a-b"),
		"clear failing":     n.Clear(ctx, broken, "k1"),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if len(n.Sent()) != 0 || len(n.Cleared()) != 0 {
		t.Errorf("recorded what it refused: %+v, %+v", n.Sent(), n.Cleared())
	}
}

func TestNotifierWaitSent(t *testing.T) {
	n := &Notifier{}
	go func() { _ = n.Send(context.Background(), channel(DefaultAdapter), request()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if got, err := n.WaitSent(ctx, 1); err != nil || len(got) != 1 {
		t.Fatalf("WaitSent = %+v, %v", got, err)
	}
	ended, stop := context.WithCancel(context.Background())
	stop()
	if _, err := n.WaitSent(ended, 2); !errors.Is(err, context.Canceled) {
		t.Errorf("WaitSent after the end = %v", err)
	}
}

func TestBoard(t *testing.T) {
	b := &Board{Left: []string{"z", "a", "gone"}}
	ctx := context.Background()
	hint := platform.Message{Title: "T", Body: "Look in the UI"}
	if err := b.Ring(ctx, "a", hint); err != nil {
		t.Fatal(err)
	}
	if err := b.Ring(ctx, "b", request()); err == nil {
		t.Error("a hint with choices was shown")
	}
	if err := b.Ring(ctx, "", hint); err == nil {
		t.Error("a hint without key was shown")
	}
	if err := b.Ring(ctx, "c", platform.Message{}); err == nil {
		t.Error("an empty hint was shown")
	}
	_ = b.Clear(ctx, "gone")
	left, err := b.Leftovers(ctx)
	if err != nil || !reflect.DeepEqual(left, []string{"a", "z"}) {
		t.Errorf("leftovers = %v, %v", left, err)
	}
	if !reflect.DeepEqual(b.Rung(), []Ring{{"a", hint}}) || !reflect.DeepEqual(b.Removed(), []string{"gone"}) {
		t.Errorf("rung %+v, removed %v", b.Rung(), b.Removed())
	}
}

// Hints rung and not removed are still shown: they are leftovers too; one removed and
// rung again is shown again.
func TestBoardLeftoversIncludeHintsStillShown(t *testing.T) {
	b := &Board{Left: []string{"old"}}
	ctx := context.Background()
	hint := platform.Message{Body: "Look in the UI"}
	for _, k := range []string{"shown", "gone", "back", "old"} {
		if err := b.Ring(ctx, k, hint); err != nil {
			t.Fatal(err)
		}
	}
	_ = b.Clear(ctx, "gone")
	_ = b.Clear(ctx, "back")
	_ = b.Ring(ctx, "back", hint)
	left, err := b.Leftovers(ctx)
	if err != nil || !reflect.DeepEqual(left, []string{"back", "old", "shown"}) {
		t.Errorf("leftovers = %v, %v", left, err)
	}
}
