// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	// Test notifications: per approver one in 30 seconds, ten a minute overall.
	testLimitPerApprover = 1
	testPeriodApprover   = 30 * time.Second
	testLimitOverall     = 10
	testPeriodOverall    = time.Minute
	candidatesTimeout    = 10 * time.Second
	// listAfterChangeTimeout is short: once a change is stored, its answer should come before
	// the browser gives up (DEFAULT_TIMEOUT_MS in web/src/lib/api/client.ts), and the checks
	// before it took some of that time.
	listAfterChangeTimeout = 3 * time.Second
)

// wireApproverDevice is a device as a change names it. Binding is the administrator's
// choice of the phone, the binding of its candidate (wireCandidateDevice); without it a
// device the person has stays as it is stored, and a new one is its candidate's phone.
type wireApproverDevice struct {
	Service  string  `json:"service"`
	Critical bool    `json:"critical"`
	Binding  *string `json:"binding"`
}

// wireStoredDevice is a stored device as the list shows it: service and critical, then
// what the adapter found behind it now (#297): state (platform.ChannelState: ok,
// missing, ambiguous, changed, no_device, unsupported, needs_choice, unknown), the
// device's name as the platform shows it (null if not known, or if the contract refuses
// it), and for ambiguous the registry ID of a device in the way (blocked_by, left out if
// none). Only ok is sent to. binding is the phone stored, opaque, left out if none is: the
// candidate with the same binding is the same phone, e.g. under its new service.
type wireStoredDevice struct {
	Service   string  `json:"service"`
	Critical  bool    `json:"critical"`
	State     string  `json:"state"`
	Name      *string `json:"name"`
	BlockedBy string  `json:"blocked_by,omitempty"`
	Binding   string  `json:"binding,omitempty"`
}

type wireReach struct {
	Normal   string `json:"normal"`
	Critical string `json:"critical"`
}

type wireApprover struct {
	UserID     string             `json:"user_id"`
	Name       string             `json:"name"`
	Devices    []wireStoredDevice `json:"devices"`
	UI         bool               `json:"ui"`
	UICritical bool               `json:"ui_critical"`
	Language   *string            `json:"language"`
	Reach      wireReach          `json:"reach"`
}

type wirePerson struct {
	UserID  string `json:"user_id"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin"`
}

// wireCandidateDevice is a candidate channel; service is the channel's address. state is
// ok for one that can be chosen, else ambiguous, no_device or unsupported
// (platform.ChannelCandidate.State); ambiguous says the one case the editor must not
// offer for choosing because another phone may have the service (#297, F6). binding is
// the adapter's identity of the phone, opaque, only for one that can be chosen: a change
// that names it chooses this phone.
type wireCandidateDevice struct {
	Service         string  `json:"service"`
	Name            string  `json:"name"`
	SuggestCritical bool    `json:"suggest_critical"`
	OwnerUserID     *string `json:"owner_user_id"`
	State           string  `json:"state"`
	Ambiguous       bool    `json:"ambiguous"`
	Binding         string  `json:"binding,omitempty"`
	channel         platform.Channel
}

// choosable tells whether d may be stored for someone who does not have it yet.
func (d wireCandidateDevice) choosable() bool {
	return d.State == string(platform.ChannelOK)
}

type wireCandidates struct {
	People  []wirePerson          `json:"people"`
	Devices []wireCandidateDevice `json:"devices"`
}

type wireApproverList struct {
	Approvers  []wireApprover `json:"approvers"`
	Candidates wireCandidates `json:"candidates"`
	// Version of the approvers; a change names the version it is based on (the first
	// change wins, a later one on an older version is a conflict).
	Version string `json:"version"`
}

// approversVersionPattern is the form of an approvers version.
var approversVersionPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// candidates are the people (person.* with a Home Assistant user, not Home-Mandate's own)
// and the devices the adapter's channel directory offers (Config.Channels), with the
// device's owner if they are one of the people. A candidate whose channel the contract
// refuses is left out; one whose name or owner it refuses (platform.CheckCandidate) keeps
// its address as name, or has no owner.
func (s *Server) candidates(ctx context.Context) (wireCandidates, error) {
	ctx, cancel := context.WithTimeout(ctx, candidatesTimeout)
	defer cancel()
	people, household, err := s.household(ctx)
	if err != nil {
		return wireCandidates{}, err
	}
	out := wireCandidates{People: people, Devices: []wireCandidateDevice{}}
	if s.cfg.Channels == nil {
		return out, nil
	}
	isPerson := func(user string) bool {
		return slices.ContainsFunc(people, func(p wirePerson) bool { return p.UserID == user })
	}
	channels, err := s.cfg.Channels.Channels(ctx, household)
	if err != nil {
		return wireCandidates{}, errors.Join(errHAUnavailable, err)
	}
	for _, c := range channels {
		c, ok := s.usableCandidate(c)
		if !ok {
			continue
		}
		state := c.State
		if state == "" {
			state = platform.ChannelOK
		}
		d := wireCandidateDevice{Service: c.Channel.Address, Name: c.Name, SuggestCritical: c.SuggestCritical, State: string(state),
			Ambiguous: state == platform.ChannelAmbiguous, Binding: c.Channel.Binding, channel: c.Channel}
		if isPerson(c.Owner) {
			d.OwnerUserID = optional(c.Owner)
		}
		out.Devices = append(out.Devices, d)
	}
	return out, nil
}

// usableCandidate is c as the settings can show it: false if the contract refuses its
// channel; a name the contract refuses is replaced by the address, an owner it refuses
// left out. The address is logged only once the contract admitted it.
func (s *Server) usableCandidate(c platform.ChannelCandidate) (platform.ChannelCandidate, bool) {
	if err := platform.CheckChannel(c.Channel); err != nil {
		s.cfg.Logger.Warn("approver device of the adapter left out", "error", err)
		return c, false
	}
	if named := (platform.ChannelCandidate{Channel: c.Channel, Name: c.Name}); platform.CheckCandidate(named) != nil {
		s.cfg.Logger.Warn("approver device of the adapter shown by its address", "address", c.Channel.Address, "field", "name")
		c.Name = c.Channel.Address
	}
	if platform.CheckCandidate(c) != nil && platform.CheckCandidate(platform.ChannelCandidate{Channel: c.Channel, Name: c.Name, Owner: c.Owner}) != nil {
		s.cfg.Logger.Warn("approver device of the adapter shown without its owner", "address", c.Channel.Address, "field", "owner")
		c.Owner = ""
	}
	if platform.CheckCandidate(c) != nil {
		// A state the contract refuses, or one that cannot be chosen with a binding, an
		// owner or a suggestion: shown as a candidate that cannot be chosen, nothing of a
		// device.
		s.cfg.Logger.Warn("approver device of the adapter shown as ambiguous", "address", c.Channel.Address, "field", "state")
		c = platform.ChannelCandidate{Channel: platform.Channel{Adapter: c.Channel.Adapter, Kind: c.Channel.Kind, Address: c.Channel.Address},
			Name: c.Channel.Address, State: platform.ChannelAmbiguous}
	}
	return c, true
}

func (s *Server) approverList(ctx context.Context) (wireApproverList, error) {
	cand, err := s.candidates(ctx)
	if err != nil {
		return wireApproverList{}, err
	}
	// The version first: a change between the two then makes the next one a conflict. The
	// other way round the old list would come with the new version, and a change based on it
	// would replace the one nobody saw.
	version, err := s.cfg.Approvers.Version(ctx)
	if err != nil {
		return wireApproverList{}, err
	}
	list, err := s.cfg.Approvers.List(ctx)
	if err != nil {
		return wireApproverList{}, err
	}
	out := wireApproverList{Approvers: make([]wireApprover, 0, len(list)), Candidates: cand, Version: version}
	for _, ap := range list {
		admin, err := s.people.IsAdmin(ctx, ap.UserID)
		if err != nil {
			return wireApproverList{}, err
		}
		normal, critical := ap.ReachBy(admin)
		w := wireApprover{UserID: ap.UserID, Name: ap.UserID, Devices: make([]wireStoredDevice, 0, len(ap.Devices)), UI: ap.UI,
			UICritical: ap.UICritical, Language: optional(ap.Language), Reach: wireReach{Normal: normal, Critical: critical}}
		if i := slices.IndexFunc(cand.People, func(p wirePerson) bool { return p.UserID == ap.UserID }); i >= 0 {
			w.Name = cand.People[i].Name
		} else if n := s.userName(ctx, ap.UserID); n != nil {
			w.Name = *n
		}
		for _, d := range ap.Devices {
			state := d.State
			if !state.Valid() {
				state = platform.ChannelUnknown
			}
			w.Devices = append(w.Devices, wireStoredDevice{Service: d.Channel.Address, Critical: d.Critical, State: string(state), Name: s.storedName(d),
				BlockedBy: d.BlockedBy, Binding: d.Channel.Binding})
		}
		out.Approvers = append(out.Approvers, w)
	}
	return out, nil
}

// storedName is the name of the stored device d as the settings can show it: nil if it is
// not known or the contract refuses it, as for a candidate (usableCandidate).
func (s *Server) storedName(d approval.Device) *string {
	if d.Name != "" && platform.CheckCandidate(platform.ChannelCandidate{Channel: d.Channel, Name: d.Name}) != nil {
		s.cfg.Logger.Warn("approver's device of the adapter shown without its name", "address", d.Channel.Address, "field", "name")
		return nil
	}
	return optional(d.Name)
}

func (s *Server) getApprovers(r *request) (any, error) {
	out, err := s.approverList(r.Context())
	if err != nil {
		return nil, unavailableOr(err)
	}
	return out, nil
}

func approverID(r *request) (string, error) {
	id := r.PathValue("id")
	if !platform.ValidSubject(id) {
		return "", fail(codeNotFound)
	}
	return id, nil
}

// putApprover saves a person's channels (decision F2). The rules of internal/approval
// apply, and the server checks against Home Assistant now: the person exists, each
// device has the Companion App, and the UI channel is only for an administrator (fail
// closed). Errors name only the field. It answers with the list, or with nothing if the
// list cannot be read once the change is stored: that is no failure of the change.
func (s *Server) putApprover(r *request) (any, error) {
	id := r.PathValue("id")
	if !platform.ValidSubject(id) {
		return nil, failField(codeInvalidInput, "/user_id")
	}
	var in struct {
		Devices     []wireApproverDevice `json:"devices"`
		UI          bool                 `json:"ui"`
		UICritical  bool                 `json:"ui_critical"`
		Language    *string              `json:"language"`
		BaseVersion string               `json:"base_version"`
	}
	if err := r.decode(&in); err != nil {
		return nil, err
	}
	if !approversVersionPattern.MatchString(in.BaseVersion) {
		return nil, failField(codeInvalidInput, "/base_version")
	}
	// The approvers as they are now, with what the adapter found behind their devices:
	// a device bound at its first resolution is stored first.
	all, err := s.cfg.Approvers.List(r.Context())
	if err != nil {
		return nil, err
	}
	var stored []approval.Device
	if i := slices.IndexFunc(all, func(a approval.Approver) bool { return a.UserID == id }); i >= 0 {
		stored = all[i].Devices
	}
	cand, err := s.candidates(r.Context())
	if err != nil {
		return nil, unavailableOr(err)
	}
	person := slices.IndexFunc(cand.People, func(p wirePerson) bool { return p.UserID == id })
	if person < 0 || id == s.cfg.Status().ServiceUser {
		return nil, failField(codeInvalidInput, "/user_id")
	}
	ap, err := approverOf(id, in.Devices, in.UI, in.UICritical, in.Language, cand.Devices, stored)
	if err != nil {
		return nil, err
	}
	admin, err := s.people.IsAdmin(r.Context(), id)
	if err != nil {
		return nil, fail(codeUnavailable)
	}
	if err := approval.CheckUI(ap, admin); err != nil {
		return nil, failField(codeInvalidInput, "/ui")
	}
	if err := s.cfg.Approvers.PutIf(r.Context(), ap, in.BaseVersion, s.actor(r)); err != nil {
		switch {
		case errors.Is(err, approval.ErrApproversChanged):
			return nil, fail(codeConflict)
		case errors.Is(err, approval.ErrInvalidUserID):
			// The user ID is no person of the sign-in source of its own, e.g. its login
			// belongs to another person.
			s.cfg.Logger.Warn("approver not stored", "approver", id, "error", err)
			return nil, failField(codeInvalidInput, "/user_id")
		case errors.Is(err, approval.ErrInvalidApprover):
			// The error names the address of a device the adapter offered (CheckCandidate:
			// printable ASCII) and why it was refused.
			s.cfg.Logger.Warn("approver not stored", "approver", id, "error", err)
			return nil, failField(codeInvalidInput, "/devices")
		}
		return nil, err
	}
	s.logReplaced(id, stored, ap.Devices)
	s.publish(event{Type: "approvers.changed"})
	s.later(s.SystemChanged) // it may ask the platform too; the answer does not wait for it
	ctx, cancel := context.WithTimeout(r.Context(), listAfterChangeTimeout)
	defer cancel()
	out, err := s.approverList(ctx)
	if err != nil {
		if r.Context().Err() == nil { // else nobody waits for the list any more
			s.cfg.Logger.Warn("approvers not read after a change, which is stored", "error", err)
		}
		return nil, nil
	}
	return out, nil
}

// logReplaced logs each device of the approver id whose phone a change replaced, by the
// phones' bindings, never by a name.
func (s *Server) logReplaced(id string, before, after []approval.Device) {
	for _, d := range after {
		i := slices.IndexFunc(before, func(b approval.Device) bool { return platform.SameDevice(b.Channel, d.Channel) })
		if i >= 0 && !d.Kept && before[i].Channel.Binding != "" && before[i].Channel.Binding != d.Channel.Binding {
			s.cfg.Logger.Info("approver's device is another phone now, chosen by an administrator", "approver", id, "address", d.Channel.Address,
				"old_binding", before[i].Channel.Binding, "new_binding", d.Channel.Binding)
		}
	}
}

// approverOf applies the rules of saving (decision F2) that need no Home Assistant:
// known devices, each named by an address that only one device has (the wire carries no
// adapter or kind until step 6), at most five, a channel, ui_critical only with ui, a UI
// language. deviceOf says which phone a device is. One phone (binding) is stored once per
// person (Approvers.PutIf).
func approverOf(id string, devices []wireApproverDevice, ui, uiCritical bool, lang *string, known []wireCandidateDevice,
	stored []approval.Device) (approval.Approver, error) {
	ap := approval.Approver{UserID: id, UI: ui, UICritical: uiCritical}
	if lang != nil {
		if *lang != "de" && *lang != "en" {
			return approval.Approver{}, failField(codeInvalidInput, "/language")
		}
		ap.Language = *lang
	}
	for _, d := range devices {
		device, err := deviceOf(d, known, stored)
		if err != nil {
			return approval.Approver{}, err
		}
		device.Critical = d.Critical
		ap.Devices = append(ap.Devices, device)
	}
	switch {
	case len(ap.Devices) > 5, len(ap.Devices) == 0 && !ap.UI:
		return approval.Approver{}, failField(codeInvalidInput, "/devices")
	case ap.UICritical && !ap.UI:
		return approval.Approver{}, failField(codeInvalidInput, "/ui_critical")
	}
	return ap, nil
}

// deviceOf is the device to store for d, a device of a change, of a person with the
// devices stored. With a binding it is the phone the administrator chose (chosenDevice).
// Without one, a device the person has stays as it is stored, whatever is behind its
// service now, so that no other change of the person chooses a phone or fails for one;
// a device they do not have yet is its candidate, which must be one that can be chosen.
func deviceOf(d wireApproverDevice, known []wireCandidateDevice, stored []approval.Device) (approval.Device, error) {
	invalid := failField(codeInvalidInput, "/devices")
	if d.Binding == nil {
		has := func(s approval.Device) bool { return s.Channel.Address == d.Service }
		if i := slices.IndexFunc(stored, has); i >= 0 {
			if slices.ContainsFunc(stored[i+1:], has) {
				return approval.Device{}, invalid // the same address in two adapters
			}
			return approval.Device{Channel: stored[i].Channel, NeedsChoice: stored[i].NeedsChoice, Kept: true}, nil
		}
	}
	i := slices.IndexFunc(known, func(c wireCandidateDevice) bool { return c.Service == d.Service })
	// The same address offered as two different channels is ambiguous on the wire.
	if i >= 0 && slices.ContainsFunc(known[i+1:], func(c wireCandidateDevice) bool { return c.Service == d.Service && c.channel != known[i].channel }) {
		return approval.Device{}, invalid
	}
	switch {
	case d.Binding != nil:
		if i < 0 {
			return approval.Device{}, fail(codeConflict)
		}
		return chosenDevice(*d.Binding, known[i], stored)
	case i < 0, !known[i].choosable():
		return approval.Device{}, invalid
	}
	return approval.Device{Channel: known[i].channel}, nil
}

// chosenDevice is the phone with binding, chosen for the service of candidate c. It must
// be the phone that has the service now, and it replaces another one stored for the
// service only if that one is missing, changed or waits for a choice (a replacement
// phone, or one renamed back). Otherwise, e.g. while the stored one cannot be checked, the
// editor's view is stale: a conflict.
func chosenDevice(binding string, c wireCandidateDevice, stored []approval.Device) (approval.Device, error) {
	if !c.choosable() || binding == "" || binding != c.channel.Binding {
		return approval.Device{}, fail(codeConflict)
	}
	if slices.ContainsFunc(stored, func(d approval.Device) bool {
		return platform.SameDevice(d.Channel, c.channel) && d.Channel.Binding != "" && d.Channel.Binding != binding && !replaceable(d.State)
	}) {
		return approval.Device{}, fail(codeConflict)
	}
	return approval.Device{Channel: c.channel}, nil
}

// replaceable tells whether a stored device in state st may be replaced by another
// phone of its address.
func replaceable(st platform.ChannelState) bool {
	return st == platform.ChannelMissing || st == platform.ChannelChanged || st == platform.ChannelNeedsChoice
}

// deleteApprover removes a person and takes them out of open requests: their answer
// then counts as anyone else's.
func (s *Server) deleteApprover(r *request) (any, error) {
	id, err := approverID(r)
	if err != nil {
		return nil, err
	}
	base := r.URL.Query()["base_version"]
	if len(base) != 1 || !approversVersionPattern.MatchString(base[0]) {
		return nil, failField(codeInvalidInput, "/base_version")
	}
	switch err := s.cfg.Approvers.RemoveIf(r.Context(), id, base[0], s.actor(r)); {
	case errors.Is(err, approval.ErrApproverNotFound):
		return nil, fail(codeNotFound)
	case errors.Is(err, approval.ErrApproversChanged):
		return nil, fail(codeConflict)
	case err != nil:
		return nil, err
	}
	s.cfg.Approvals.Withdraw(id)
	s.publish(event{Type: "approvers.changed"})
	s.SystemChanged()
	return nil, nil
}

// wireTestResult is what a test notification did: for each stored device whether it
// went out (sent), with the state the adapter found behind it (wireStoredDevice).
type wireTestResult struct {
	Devices []wireTestDevice `json:"devices"`
}

type wireTestDevice struct {
	Service string `json:"service"`
	State   string `json:"state"`
	Sent    bool   `json:"sent"`
}

// Why a test notification reached no device (errorBody.Reason).
const (
	reasonNotReachable   = "not_reachable"   // the adapter found no device reaching its phone
	reasonDeliveryFailed = "delivery_failed" // Home Assistant did not deliver it
)

// testApprover sends a neutral test notification to the person's stored devices: no
// buttons, no nonce, nothing of a request. The answer tells each device's result; if
// every device refused it, it is unavailable with the reason.
func (s *Server) testApprover(r *request) (any, error) {
	id, err := approverID(r)
	if err != nil {
		return nil, err
	}
	list, err := s.cfg.Approvers.List(r.Context())
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(a approval.Approver) bool { return a.UserID == id })
	if i < 0 {
		return nil, fail(codeNotFound)
	}
	if ok, wait := s.limits.allow("test:"+id, testLimitPerApprover, testPeriodApprover); !ok {
		return nil, failRetry(codeRateLimited, wait)
	}
	if ok, wait := s.limits.allow("test", testLimitOverall, testPeriodOverall); !ok {
		return nil, failRetry(codeRateLimited, wait)
	}
	lang, ok := i18n.Parse(list[i].Language)
	if !ok {
		lang = i18n.Pick(s.cfg.Status().Language)
	}
	n := platform.Message{Title: i18n.T(lang, i18n.ApprovalTestTitle, nil), Body: i18n.T(lang, i18n.ApprovalTestMessage, nil)}
	devices := list[i].Devices
	if s.cfg.Notifier == nil { // nothing can be sent: a device makes it unavailable
		if len(devices) > 0 {
			return nil, fail(codeUnavailable)
		}
		return wireTestResult{Devices: []wireTestDevice{}}, nil
	}
	out := wireTestResult{Devices: make([]wireTestDevice, 0, len(devices))}
	sent, unreachable := 0, 0
	for _, d := range devices {
		state := d.State
		if !state.Valid() {
			state = platform.ChannelUnknown
		}
		result := wireTestDevice{Service: d.Channel.Address, State: string(state)}
		switch err := s.cfg.Notifier.Send(r.Context(), d.Channel, n); {
		case err == nil:
			result.Sent = true
			sent++
		case errors.Is(err, platform.ErrUnreachableChannel):
			unreachable++
			s.cfg.Logger.Warn("test notification not delivered", "approver", id, "notify_service", d.Channel.Address, "error", err)
		default:
			s.cfg.Logger.Warn("test notification not delivered", "approver", id, "notify_service", d.Channel.Address, "error", err)
		}
		out.Devices = append(out.Devices, result)
	}
	switch {
	case sent > 0 || len(devices) == 0:
		return out, nil
	case unreachable == len(devices):
		return nil, failReason(codeUnavailable, reasonNotReachable)
	}
	return nil, failReason(codeUnavailable, reasonDeliveryFailed)
}
