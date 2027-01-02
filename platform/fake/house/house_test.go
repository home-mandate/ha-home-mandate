// SPDX-License-Identifier: AGPL-3.0-or-later

package house_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// long is how long a test waits for something that must come.
const long = 30 * time.Second

// vocab admits everything the house has.
type vocab struct{}

func (vocab) Category(c string) bool {
	return slices.Contains([]string{"light", "lock", "gate", "cover", "climate", "camera", "media"}, c)
}
func (v vocab) Action(category, action string) bool { return v.Category(category) && action != "" }

// core is a host that keeps the rules of the contract, as the gateway does: it holds the
// directory as the messages make it and fails the test for everything it would refuse.
type core struct {
	t *testing.T

	mu        sync.Mutex
	seen      []string // the messages by kind, in order
	status    platform.Status
	dir       platform.Snapshot
	states    map[string]platform.State
	answers   []platform.Answer
	dismissed []platform.Dismissal
	needFull  bool // answers the next directory message with NeedFull
}

func (c *core) saw(kind string) { c.seen = append(c.seen, kind) }

func (c *core) Status(s platform.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.Behind < c.status.Behind {
		c.t.Errorf("revision %d after %d", s.Behind, c.status.Behind)
	}
	c.status = s
	c.saw("status")
}

func (c *core) take(s platform.Snapshot) platform.Ack {
	got, rejected, err := platform.Check(s, vocab{})
	if err != nil || len(rejected) > 0 {
		c.t.Errorf("directory refused: %v %v", err, rejected)
	}
	if got.Rev > c.status.Behind {
		c.t.Errorf("directory of revision %d, the status tells of %d", got.Rev, c.status.Behind)
	}
	c.dir = s
	c.states = map[string]platform.State{}
	for _, st := range got.States {
		c.states[st.ID] = st
	}
	full := c.needFull
	c.needFull = false
	return platform.Ack{NeedFull: full, Rejected: rejected}
}

func (c *core) Directory(s platform.Snapshot) platform.Ack {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saw("directory")
	return c.take(s)
}

func (c *core) Changed(u platform.Update) platform.Ack {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saw("changed")
	c.dir.States = nil
	for _, st := range c.states {
		c.dir.States = append(c.dir.States, st)
	}
	next, err := platform.Apply(c.dir, u)
	if err != nil {
		c.t.Errorf("update refused: %v", err)
		return platform.Ack{NeedFull: true}
	}
	return c.take(next)
}

func (c *core) States(u platform.StateUpdate) platform.Ack {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saw("states")
	got, rejected, err := platform.CheckStates(u, func(id string) (string, bool) {
		i := slices.IndexFunc(c.dir.Resources, func(r platform.Resource) bool { return r.ID == id })
		if i < 0 {
			return "", false
		}
		return c.dir.Resources[i].Category, true
	}, vocab{})
	if err != nil || len(rejected) > 0 {
		c.t.Errorf("states refused: %v %v", err, rejected)
	}
	for _, st := range got.States {
		c.states[st.ID] = st
	}
	return platform.Ack{Rejected: rejected}
}

func (c *core) Home(h platform.Home) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, rejected := platform.CheckHome(h); len(rejected) > 0 {
		c.t.Errorf("household refused: %v", rejected)
	}
	c.saw("home")
}

func (c *core) Account(a platform.Account) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a.Subject != house.Service {
		c.t.Errorf("own account %q", a.Subject)
	}
	c.saw("account")
}

func (c *core) ChannelsChanged() {}

func (c *core) Answered(a platform.Answer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers = append(c.answers, a)
}

func (c *core) Dismissed(d platform.Dismissal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dismissed = append(c.dismissed, d)
}

// until waits for ok, which is called with the core's lock held.
func (c *core) until(what string, ok func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(long)
	for {
		c.mu.Lock()
		done := ok()
		c.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("no %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// reads waits until the reading name of the device id is want.
func (c *core) reads(id, name string, want platform.Value) {
	c.t.Helper()
	c.until(id+" "+name, func() bool { return c.states[id].Readings[name].Value == want })
}

func text(s string) platform.Value    { return platform.Value{Kind: platform.KindText, Text: s} }
func number(n float64) platform.Value { return platform.Value{Kind: platform.KindNumber, Number: n} }

// running is a house that reports to a core, every message through JSON.
func running(t *testing.T, o house.Options) (*house.House, *core, platform.Parts) {
	t.Helper()
	h, err := house.New(o)
	if err != nil {
		t.Fatal(err)
	}
	c := &core{t: t}
	a := fake.AdapterJSON(t, h)
	parts, err := platform.CheckAdapter(a)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, c) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v", err)
		}
		if r := h.Rejected(); len(r) > 0 {
			t.Errorf("the core refused %v", r)
		}
	})
	c.until("directory", func() bool { return len(c.dir.Resources) > 0 })
	return h, c, parts
}

// commandID numbers the commands: the house takes none twice.
var commandID = 0

// command is a command to the device id of the house as it is in the core's directory.
func (c *core) command(id, action string, params map[string]platform.Value) platform.Command {
	c.mu.Lock()
	defer c.mu.Unlock()
	commandID++
	cmd := platform.Command{ID: fmt.Sprintf("c-%d", commandID), Action: action, Params: params,
		Deadline: time.Now().Add(long)}
	for _, r := range c.dir.Resources {
		if r.ID == id {
			cmd.Target = platform.Target{ID: r.ID, Identity: r.Identity, Category: r.Category}
		}
	}
	return cmd
}

func TestTheHouseTellsOfItselfInTheContractsOrder(t *testing.T) {
	h, c, _ := running(t, house.Options{})
	if h.Name() != "house" {
		t.Errorf("name %q", h.Name())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := []string{"status", "home", "account", "directory"}; !slices.Equal(c.seen, want) {
		t.Errorf("messages %v, want %v", c.seen, want)
	}
	if len(c.dir.Resources) != len(c.states) {
		t.Errorf("%d devices, %d states", len(c.dir.Resources), len(c.states))
	}
}

// The core decides nothing on a directory that is too old: the house sends it again in time,
// also if nothing changed.
func TestTheDirectoryIsNeverTooOld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c, _ := running(t, house.Options{})
		for range 3 {
			time.Sleep(platform.MaxDirectoryAge)
			c.mu.Lock()
			if age := time.Since(c.dir.Started); age >= platform.MaxDirectoryAge {
				t.Errorf("the directory is %v old", age)
			}
			c.mu.Unlock()
		}
	})
}

// Every action changes its device, and the house reports the new state.
func TestACommandChangesTheDeviceAndTheStateIsReported(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	for _, tc := range []struct {
		device, action string
		params         map[string]platform.Value
		reading        string
		want           platform.Value
	}{
		{house.HallLamp, "turn_on", nil, "state", text("on")},
		{house.HallLamp, "set", map[string]platform.Value{"brightness": number(40)}, "brightness", number(40)},
		{house.HallLamp, "set", map[string]platform.Value{"color_temp_kelvin": number(3000)}, "color_mode", text("color_temp")},
		{house.HallLamp, "set", map[string]platform.Value{"brightness": number(0)}, "state", text("off")},
		{house.KitchenLamp, "turn_on", nil, "state", text("on")},
		{house.KitchenLamp, "turn_off", nil, "state", text("off")},
		{house.FrontDoor, "unlock", nil, "state", text("unlocked")},
		{house.FrontDoor, "lock", nil, "state", text("locked")},
		{house.GarageDoor, "open", nil, "position", number(100)},
		{house.GarageDoor, "close", nil, "state", text("closed")},
		{house.Blind, "set_position", map[string]platform.Value{"position": number(30)}, "position", number(30)},
		{house.Blind, "stop", nil, "state", text("open")},
		{house.Blind, "set_position", map[string]platform.Value{"position": number(0)}, "state", text("closed")},
		{house.Thermostat, "set_temperature", map[string]platform.Value{"temperature": number(2150)}, "setpoint", number(21.5)},
		{house.Thermostat, "set_mode", map[string]platform.Value{"mode": text("off")}, "state", text("off")},
		{house.LivingPlayer, "set_volume", map[string]platform.Value{"volume": number(55)}, "volume", number(55)},
		{house.LivingPlayer, "play", nil, "state", text("playing")},
	} {
		if r := platform.Dispatch(t.Context(), parts.Executor, c.command(tc.device, tc.action, tc.params)); r.Outcome != platform.OutcomeDone {
			t.Errorf("%s %s = %+v", tc.device, tc.action, r)
			continue
		}
		c.reads(tc.device, tc.reading, tc.want)
	}
	if n := len(h.Commands()); n != 17 {
		t.Errorf("%d commands kept", n)
	}
	if got := h.States()[house.LivingPlayer].Readings["volume"].Value; got != number(55) {
		t.Errorf("volume %+v", got)
	}
}

// What the contract refuses never reaches a device.
func TestTheHouseRefusesWhatTheContractRefuses(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	edit := func(cmd platform.Command, f func(*platform.Command)) platform.Command { f(&cmd); return cmd }
	lamp := func() platform.Command { return c.command(house.HallLamp, "turn_on", nil) }
	sent := lamp()
	if r := parts.Executor.Execute(t.Context(), sent); r.Outcome != platform.OutcomeDone {
		t.Fatalf("first = %+v", r)
	}
	for name, tc := range map[string]struct {
		cmd  platform.Command
		want platform.Outcome
	}{
		"the same command again":  {sent, platform.OutcomeRefusedByAdapter},
		"another identity":        {edit(lamp(), func(c *platform.Command) { c.Target.Identity = "other" }), platform.OutcomeRefusedByAdapter},
		"another category":        {edit(lamp(), func(c *platform.Command) { c.Target.Category = "media" }), platform.OutcomeRefusedByAdapter},
		"an unknown device":       {edit(lamp(), func(c *platform.Command) { c.Target.ID = "cellar/lamp" }), platform.OutcomeRefusedByAdapter},
		"an unknown action":       {c.command(house.PorchCamera, "snapshot", nil), platform.OutcomeRefusedByAdapter},
		"a read":                  {c.command(house.HallLamp, "read", nil), platform.OutcomeRefusedByAdapter},
		"an unknown parameter":    {c.command(house.HallLamp, "turn_on", map[string]platform.Value{"x": number(1)}), platform.OutcomeRefusedByAdapter},
		"an unknown lamp setting": {c.command(house.HallLamp, "set", map[string]platform.Value{"hue": number(1)}), platform.OutcomeRefusedByAdapter},
		"nothing to set":          {c.command(house.HallLamp, "set", nil), platform.OutcomeRefusedByAdapter},
		"half a percent":          {c.command(house.HallLamp, "set", map[string]platform.Value{"brightness": number(0.5)}), platform.OutcomeRefusedByAdapter},
		"too warm":                {c.command(house.Thermostat, "set_temperature", map[string]platform.Value{"temperature": number(9000)}), platform.OutcomeRefusedByAdapter},
		"no position":             {c.command(house.Blind, "set_position", nil), platform.OutcomeRefusedByAdapter},
		"an unknown mode":         {c.command(house.Thermostat, "set_mode", map[string]platform.Value{"mode": text("dry")}), platform.OutcomeRefusedByAdapter},
		"a deadline that passed":  {edit(lamp(), func(c *platform.Command) { c.Deadline = time.Now().Add(-time.Second) }), platform.OutcomeNotSent},
	} {
		if r := parts.Executor.Execute(t.Context(), tc.cmd); r.Outcome != tc.want {
			t.Errorf("%s = %+v, want %s", name, r, tc.want)
		}
	}
	if n := len(h.Commands()); n != 1 {
		t.Errorf("%d commands reached the house, want 1", n)
	}
	// Every call is kept with its outcome, also those the house refused: a test sees what the
	// core asked for too often or wrongly.
	calls, again := h.Calls(), 0
	for _, call := range calls[1:] {
		if call.Sent || (call.Outcome != platform.OutcomeRefusedByAdapter && call.Outcome != platform.OutcomeNotSent) || call.Detail == "" {
			t.Errorf("call = %+v", call)
		}
		if call.Command.ID == sent.ID {
			again++
		}
	}
	if len(calls) != 15 || !calls[0].Sent || calls[0].Outcome != platform.OutcomeDone || again != 1 {
		t.Errorf("%d calls, the first %+v, %d repeated", len(calls), calls[0], again)
	}
}

// A command under way when the connection is lost has no answer any more, whatever happens
// later: nobody knows whether it was carried out.
func TestAHangingCommandWhoseConnectionIsLost(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	if err := h.Next(house.FaultHang); err != nil {
		t.Fatal(err)
	}
	answer, cmd := make(chan platform.Result, 1), c.command(house.FrontDoor, "unlock", nil)
	go func() { answer <- parts.Executor.Execute(t.Context(), cmd) }()
	c.reads(house.FrontDoor, "state", text("unlocked"))
	if calls := h.Calls(); len(calls) != 1 || !calls[0].Sent || calls[0].Outcome != "" {
		t.Errorf("calls while it hangs = %+v", calls)
	}
	if err := h.Disconnect(); err != nil {
		t.Fatal(err)
	}
	// The loss ends it, not the command's deadline.
	if r := <-answer; r.Outcome != platform.OutcomeUnknown || !strings.Contains(r.Detail, "connection was lost") {
		t.Errorf("after the loss = %+v", r)
	}
	if calls := h.Calls(); calls[0].Outcome != platform.OutcomeUnknown {
		t.Errorf("calls = %+v", calls)
	}
	if err := h.Reconnect(); err != nil {
		t.Fatal(err)
	}
}

// Before Run and after it every part answers with an error, and nothing is sent.
func TestAHouseThatDoesNotRun(t *testing.T) {
	h, err := house.New(house.Options{})
	if err != nil {
		t.Fatal(err)
	}
	parts := h.Parts()
	silent := func(when string) {
		t.Helper()
		if _, err := parts.Identity.Persons(t.Context()); !errors.Is(err, house.ErrAway) {
			t.Errorf("persons %s: %v", when, err)
		}
		if _, err := parts.Channels.Channels(t.Context(), nil); !errors.Is(err, house.ErrAway) {
			t.Errorf("channels %s: %v", when, err)
		}
		if r := parts.Executor.Execute(t.Context(), platform.Command{ID: "c", Deadline: time.Now().Add(long)}); r.Outcome != platform.OutcomeNotSent {
			t.Errorf("command %s = %+v", when, r)
		}
	}
	silent("before Run")
	c := &core{t: t}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx, c) }()
	c.until("directory", func() bool { return len(c.dir.Resources) > 0 })
	cancel()
	<-done
	silent("after Run")
}

func TestTheNextCommandCanFailOrHang(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	if err := h.Next("explode"); !errors.Is(err, house.ErrUnknownFault) {
		t.Errorf("unknown fault: %v", err)
	}
	next := func(f house.Fault) {
		t.Helper()
		if err := h.Next(f); err != nil {
			t.Fatal(err)
		}
	}
	next(house.FaultFail)
	if r := parts.Executor.Execute(t.Context(), c.command(house.FrontDoor, "unlock", nil)); r.Outcome != platform.OutcomeRefusedByPlatform {
		t.Errorf("failing = %+v", r)
	}
	if got := h.States()[house.FrontDoor].Readings["state"].Value; got != text("locked") {
		t.Errorf("after a failure the door is %v", got)
	}

	// Hanging until the end of the command: the device acted, nobody knows.
	next(house.FaultHang)
	ctx, cancel := context.WithCancel(t.Context())
	answer := make(chan platform.Result, 1)
	cmd := c.command(house.FrontDoor, "unlock", nil)
	go func() { answer <- parts.Executor.Execute(ctx, cmd) }()
	c.reads(house.FrontDoor, "state", text("unlocked"))
	cancel()
	if r := <-answer; r.Outcome != platform.OutcomeUnknown {
		t.Errorf("hanging = %+v", r)
	}

	// Hanging until it is released.
	next(house.FaultHang)
	cmd = c.command(house.FrontDoor, "lock", nil)
	go func() { answer <- parts.Executor.Execute(t.Context(), cmd) }()
	c.reads(house.FrontDoor, "state", text("locked"))
	h.Release()
	if r := <-answer; r.Outcome != platform.OutcomeDone {
		t.Errorf("released = %+v", r)
	}
}

func TestADeviceThatCannotBeReached(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	if err := h.SetAvailable("cellar/lamp", false); !errors.Is(err, house.ErrUnknownDevice) {
		t.Errorf("unknown device: %v", err)
	}
	if err := h.SetAvailable(house.HallLamp, false); err != nil {
		t.Fatal(err)
	}
	c.until("unavailable lamp", func() bool { return !c.states[house.HallLamp].Available })
	if r, ok := c.states[house.HallLamp].Readings["state"]; !ok || r.Quality != platform.QualityUnknown {
		t.Errorf("state of a lamp out of reach = %+v, want one nobody knows", r)
	}
	if r := parts.Executor.Execute(t.Context(), c.command(house.HallLamp, "turn_on", nil)); r.Outcome != platform.OutcomeRefusedByPlatform {
		t.Errorf("command = %+v", r)
	}
	if err := h.SetAvailable(house.HallLamp, true); err != nil {
		t.Fatal(err)
	}
	c.reads(house.HallLamp, "state", text("off"))
}

// Renames come as updates of the directory; a device under another ID keeps its identity
// and brings its state along.
func TestRenames(t *testing.T) {
	h, c, _ := running(t, house.Options{})
	if err := h.RenameDevice(house.HallLamp, "Ceiling lamp", ""); err != nil {
		t.Fatal(err)
	}
	named := func(id, name string) func() bool {
		return func() bool {
			return slices.ContainsFunc(c.dir.Resources, func(r platform.Resource) bool {
				return r.ID == id && r.Name == name && r.Identity == "house-light-hall"
			})
		}
	}
	c.until("new name", named(house.HallLamp, "Ceiling lamp"))
	if err := h.RenameDevice(house.HallLamp, "Ceiling lamp", "hall/ceiling"); err != nil {
		t.Fatal(err)
	}
	c.until("new ID", named("hall/ceiling", "Ceiling lamp"))
	c.reads("hall/ceiling", "state", text("off"))
	if err := h.RenameArea("hall", "Entrance"); err != nil {
		t.Fatal(err)
	}
	c.until("new area name", func() bool {
		return slices.ContainsFunc(c.dir.Areas, func(a platform.Area) bool { return a.ID == "hall" && a.Name == "Entrance" && a.Parent == "ground" })
	})
	c.mu.Lock()
	if !slices.Contains(c.seen, "changed") || slices.ContainsFunc(c.dir.Resources, func(r platform.Resource) bool { return r.ID == house.HallLamp }) {
		t.Errorf("messages %v, directory %+v", c.seen, c.dir.Resources)
	}
	c.mu.Unlock()
	for name, err := range map[string]error{
		"unknown device": h.RenameDevice("cellar/lamp", "x", ""),
		"unknown area":   h.RenameArea("cellar", "x"),
	} {
		if !errors.Is(err, house.ErrUnknownDevice) && !errors.Is(err, house.ErrUnknownArea) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := h.RenameDevice(house.KitchenLamp, "x", "hall/ceiling"); !errors.Is(err, house.ErrTaken) {
		t.Errorf("taken ID: %v", err)
	}
	if err := errors.Join(h.RenameDevice(house.KitchenLamp, "", ""), h.RenameArea("hall", "")); !errors.Is(err, house.ErrName) {
		t.Errorf("no name: %v", err)
	}
}

func TestACoreThatAsksForEverythingGetsIt(t *testing.T) {
	h, c, _ := running(t, house.Options{})
	c.mu.Lock()
	c.needFull = true
	c.seen = nil
	c.mu.Unlock()
	if err := h.RenameDevice(house.HallLamp, "Ceiling lamp", ""); err != nil {
		t.Fatal(err)
	}
	c.until("whole directory", func() bool {
		i := slices.Index(c.seen, "changed")
		return i >= 0 && slices.Contains(c.seen[i:], "directory")
	})
}

// While the house is away nothing is told and everything asked of it fails at once; what
// happened meanwhile comes with the next connection.
func TestTheHouseGoesAndComesBack(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	if err := h.Reconnect(); !errors.Is(err, house.ErrConnected) {
		t.Errorf("reconnected while connected: %v", err)
	}
	cmd := c.command(house.HallLamp, "turn_on", nil)
	if err := h.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if err := h.Disconnect(); !errors.Is(err, house.ErrAway) {
		t.Errorf("disconnected twice: %v", err)
	}
	c.until("lost connection", func() bool { return !c.status.Connected })
	if r := parts.Executor.Execute(t.Context(), cmd); r.Outcome != platform.OutcomeNotSent {
		t.Errorf("command = %+v", r)
	}
	ch := phoneOf(t, house.Approver)
	_, persons := parts.Identity.Persons(t.Context())
	_, household := parts.Identity.HouseholdPersons(t.Context())
	_, listed := parts.Channels.Channels(t.Context(), nil)
	_, resolved := parts.Channels.Resolve(t.Context(), []platform.Channel{ch})
	_, left := parts.Board.Leftovers(t.Context())
	for name, err := range map[string]error{"persons": persons, "household": household, "channels": listed, "resolve": resolved, "leftovers": left,
		"ring": parts.Board.Ring(t.Context(), "k", platform.Message{Title: "t", Body: "b"}), "clear": parts.Notifier.Clear(t.Context(), ch, "k"),
		"send": parts.Notifier.Send(t.Context(), ch, platform.Message{Title: "t", Body: "b"})} {
		if !errors.Is(err, house.ErrAway) {
			t.Errorf("%s while away: %v", name, err)
		}
	}
	if err := h.SetAvailable(house.KitchenLamp, false); err != nil {
		t.Fatal(err)
	}
	if err := h.RenameDevice(house.HallLamp, "Ceiling lamp", "hall/ceiling"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.seen = nil
	c.mu.Unlock()
	if err := h.Reconnect(); err != nil {
		t.Fatal(err)
	}
	c.until("everything again", func() bool { return len(c.seen) >= 4 })
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := []string{"status", "home", "account", "directory"}; !slices.Equal(c.seen, want) {
		t.Errorf("messages %v, want %v", c.seen, want)
	}
	if _, ok := c.states["hall/ceiling"]; !ok || c.states[house.KitchenLamp].Available {
		t.Errorf("states %+v", c.states)
	}
}

// A house whose connection is down when the gateway starts tells nothing until it is back.
func TestAHouseThatIsAwayAtFirst(t *testing.T) {
	h, err := house.New(house.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Disconnect(); err != nil {
		t.Fatal(err)
	}
	c := &core{t: t}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx, c) }()
	if err := h.Reconnect(); err != nil {
		t.Fatal(err)
	}
	c.until("directory", func() bool { return len(c.dir.Resources) > 0 })
	cancel()
	<-done
}

func TestNewsTellsOfEveryChange(t *testing.T) {
	h, _, _ := running(t, house.Options{})
	news := h.News()
	select {
	case <-news:
		t.Fatal("news of nothing")
	default:
	}
	if err := h.SetAvailable(house.HallLamp, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-news:
	default:
		t.Error("a change without news")
	}
}
