// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/home-mandate/spec/evaluator"
	"github.com/home-mandate/spec/jws"

	"github.com/home-mandate/ha-home-mandate/internal/admission"
	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/removal"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const databaseFile = "home-mandate.db"

// removal removes revoked agents and mandates of the opened database.
func (s *state) removal() *removal.Service {
	return removal.New(s.store.DB(), s.agents, s.mandates)
}

// localAdmin is the actor of changes made with the administration commands.
// Its ID is reserved (people.CommandLine): never a person or an approver.
var localAdmin = audit.Actor{Kind: audit.ActorUser, ID: people.CommandLine}

// errBrokenLog is reported by audit verify; the details are printed already.
var errBrokenLog = errors.New("audit log is broken")

// state is the opened database with everything built on it.
type state struct {
	// signer signs the checkpoints of the audit log.
	signer    *audit.Signer
	cfg       Config
	program   Program
	store     *store.Store
	household string
	log       *audit.Log
	agents    *agent.Store
	mandates  *mandate.Store
	admission *admission.Store
	approvers *approval.Approvers
	// persons are the gateway's persons; serve and the command line keep their own over
	// the same database.
	persons *people.Store
	// journal is the approval journal; serve gives it its logger.
	journal *approval.Journal
	// intents is the intent store; serve gives it its logger.
	intents *intent.Store
}

// openState opens the database for the administration commands; they need the data
// directory only, no Home Assistant credentials.
func openState(ctx context.Context, c CommandLine) (*state, error) {
	dir, err := c.dataDir()
	if err != nil {
		return nil, err
	}
	s, err := openStore(ctx, dir, peopleOf{adapter: c.Adapter, check: c.CheckChannel})
	if err != nil {
		return nil, err
	}
	// The command line never creates the key: serve does on its first start.
	if err := attachSigner(ctx, s, keyPath(dir, c.Env.Getenv(envAuditKeyFile)), false); err != nil {
		_ = s.store.Close()
		return nil, err
	}
	return s, nil
}

// dataDir is the data directory: the platform's where it decides, else HM_DATA_DIR.
func (c CommandLine) dataDir() (string, error) {
	if c.DataDir != "" {
		return c.DataDir, nil
	}
	return dataDir(c.Env.Getenv("HM_DATA_DIR"))
}

// attachSigner gives the audit log the key at path for its checkpoints, so that it writes them
// and verifies how far the log is anchored. A missing key is created only with create
// and only while the log has no checkpoints: a new key could not verify them. Without
// create and without a key, the log stays without signer.
func attachSigner(ctx context.Context, s *state, path string, create bool) error {
	checkpoints, err := s.log.HasCheckpoints(ctx)
	if err != nil {
		return err
	}
	signer, err := loadSigner(ctx, s.store, path, create && !checkpoints)
	switch {
	case errors.Is(err, fs.ErrNotExist) && checkpoints:
		return fmt.Errorf("audit checkpoint key %s is missing although the audit log has checkpoints: restore the key; a new one could not verify them", path)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	s.signer = signer
	s.log.SetSigner(signer)
	return nil
}

// peopleOf is what the database needs of a platform: the name of its adapter, which is where
// people sign in, and the check of the channels it delivers to, nil if it has none.
type peopleOf struct {
	adapter string
	check   approval.ChannelCheck
}

func openStore(ctx context.Context, dataDir string, of peopleOf) (*state, error) {
	st, err := store.Open(ctx, filepath.Join(dataDir, databaseFile))
	if err != nil {
		return nil, err
	}
	household, err := st.Household(ctx)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	issuer, err := mandateIssuer(ctx, st)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	log := audit.New(st.DB(), household)
	agents, mandates := agent.New(st.DB(), log), mandate.New(st.DB(), log, household, issuer)
	// The gateway's one sign-in source (AN-F1): its adapter.
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: of.adapter})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	checks := map[string]approval.ChannelCheck{}
	if of.check != nil {
		checks[of.adapter] = of.check
	}
	approvers := approval.NewApprovers(st.DB(), log, checks, persons)
	adm := admission.New(st.DB(), log, agents, mandates, household)
	// The admitting human stands for the placeholder only as a person (the command line
	// is none); they became one when they signed in.
	adm.SetPersons(persons.IsPerson)
	// The approvers placeholder of templates stands for them, with the admitting human.
	adm.SetApprovers(func(ctx context.Context) ([]string, error) {
		list, err := approvers.List(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(list))
		for i, a := range list {
			ids[i] = a.UserID
		}
		return ids, nil
	})
	return &state{store: st, household: household, log: log, agents: agents, mandates: mandates,
		admission: adm, approvers: approvers, persons: persons, journal: approval.NewJournal(st.DB(), nil), intents: intent.New(st.DB(), nil)}, nil
}

// settingMandateIssuer holds the issuer of the mandates this installation stores.
const settingMandateIssuer = "mandate_issuer"

// mandateIssuer returns the URI this installation issues mandates as (SPEC-v0 section
// 3.5), created once. It must never change: a mandate with a version only follows one
// of the same issuer.
func mandateIssuer(ctx context.Context, st *store.Store) (string, error) {
	return st.SettingOnce(ctx, settingMandateIssuer, "urn:uuid:"+newUUID())
}

// withState opens the state, runs fn and reports its error.
func withState(ctx context.Context, c CommandLine, fn func(*state) error) int {
	s, err := openState(ctx, c)
	if err != nil {
		fmt.Fprintln(c.Env.Stderr, "home-mandate:", permissionHint(err, os.Getuid(), os.Getgid()))
		return ExitFailure
	}
	defer s.store.Close()
	if err := fn(s); err != nil {
		if !errors.Is(err, errBrokenLog) {
			fmt.Fprintln(c.Env.Stderr, "home-mandate:", err)
		}
		return ExitFailure
	}
	return ExitOK
}

func agentCommand(ctx context.Context, c CommandLine, args []string) int {
	if len(args) == 0 {
		return usageError(c, "agent needs a subcommand")
	}
	switch args[0] {
	case "list":
		return withState(ctx, c, func(s *state) error {
			agents, err := s.agents.List(ctx)
			for _, a := range agents {
				fmt.Fprintf(c.Env.Stdout, "%s\t%s\t%s\n", a.ClientID, listStatus(a.Status, a.RemovedAt), a.DisplayName)
			}
			return err
		})
	case "remove":
		return removeAgentCommand(ctx, c, args[1:])
	case "revoke":
		if len(args) != 2 {
			return usageError(c, "agent revoke needs CLIENT_ID")
		}
		return withState(ctx, c, func(s *state) error { return s.agents.Revoke(ctx, args[1], localAdmin) })
	default:
		return usageError(c, fmt.Sprintf("unknown agent subcommand %q", args[0]))
	}
}

// removeAgentCommand removes a revoked agent, with --with-mandates its mandates too, or
// with --all-revoked every revoked agent with its mandates and every other revoked
// mandate, as "Remove all revoked" in the UI does (issue #21).
func removeAgentCommand(ctx context.Context, c CommandLine, args []string) int {
	switch {
	case len(args) == 1 && args[0] == "--all-revoked":
		return withState(ctx, c, func(s *state) error {
			res, err := s.removal().RemoveRevoked(ctx, localAdmin)
			fmt.Fprintf(c.Env.Stdout, "removed %d agents and %d mandates\n", len(res.Agents), len(res.Mandates))
			return err
		})
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"), len(args) == 2 && args[0] == "--with-mandates" && !strings.HasPrefix(args[1], "-"):
		clientID := args[len(args)-1]
		return withState(ctx, c, func(s *state) error {
			res, err := s.removal().RemoveAgent(ctx, clientID, removal.AgentOptions{Mandates: len(args) == 2}, localAdmin)
			if err != nil {
				return err
			}
			fmt.Fprintln(c.Env.Stdout, "removed agent", clientID)
			for _, id := range res.Mandates {
				fmt.Fprintln(c.Env.Stdout, "removed mandate", id)
			}
			return nil
		})
	}
	return usageError(c, "agent remove needs [--with-mandates] CLIENT_ID or --all-revoked")
}

// listStatus is the status the lists print: removed for a removed one (it stays revoked).
func listStatus(status string, removedAt time.Time) string {
	if !removedAt.IsZero() {
		return "removed"
	}
	return status
}

// emergencyStopCommand switches the emergency stop. It takes effect in a running gateway
// at once: the stop and the token revocation are read from the database per request.
func emergencyStopCommand(ctx context.Context, c CommandLine, args []string) int {
	if len(args) == 2 && args[0] == "on" && args[1] == "--revoke-tokens" {
		return withState(ctx, c, func(s *state) error {
			if _, err := s.agents.WithdrawAllTokens(ctx, localAdmin); err != nil {
				return err
			}
			fmt.Fprintln(c.Env.Stdout, "emergency stop active: agents blocked, all tokens revoked")
			return nil
		})
	}
	if len(args) != 1 {
		return usageError(c, "emergency-stop needs on [--revoke-tokens], off or status")
	}
	switch args[0] {
	case "status":
		return withState(ctx, c, func(s *state) error {
			on, err := s.agents.EmergencyStopActive(ctx)
			if err == nil {
				fmt.Fprintln(c.Env.Stdout, "emergency stop:", onOff(on))
			}
			return err
		})
	case "on", "off":
		on := args[0] == "on"
		return withState(ctx, c, func(s *state) error {
			changed, err := s.agents.SetEmergencyStop(ctx, on, localAdmin)
			switch {
			case err != nil:
				return err
			case !changed:
				fmt.Fprintln(c.Env.Stdout, "emergency stop already", onOff(on))
			case on:
				fmt.Fprintln(c.Env.Stdout, "emergency stop activated: agents blocked")
			default:
				fmt.Fprintln(c.Env.Stdout, "emergency stop released")
			}
			return nil
		})
	default:
		return usageError(c, fmt.Sprintf("unknown emergency-stop argument %q", args[0]))
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// approverCommand manages who receives approval requests on which devices. The UI
// channel is set in the UI only, where administrator rights are checked; adding
// devices here keeps it. The command line runs without Home Assistant: the devices given
// replace the person's devices without a binding, also one bound before (e.g. for a
// replacement phone of the same name); the gateway binds each at its first resolution
// if exactly one phone has its service. Without the platform nobody here knows which account
// is Home-Mandate's own either: adding it is not refused, but it is never asked and no
// answer of it counts (approval.Service).
func approverCommand(ctx context.Context, c CommandLine, args []string) int {
	switch {
	case (len(args) == 3 || len(args) == 4) && args[0] == "add":
		if c.CheckChannel == nil {
			return incomplete(c, "cannot add an approver: there is no check of the platform's channels")
		}
		ap := approval.Approver{UserID: args[1], Devices: c.parseDevices(args[2])}
		for _, d := range ap.Devices {
			if err := c.CheckChannel(d.Channel); err != nil {
				return usageError(c, fmt.Sprintf("%q cannot be added: %s", d.Channel.Address, refusalOf(err)))
			}
		}
		if len(args) == 4 {
			ap.Language = args[3]
		}
		return withState(ctx, c, func(s *state) error {
			list, err := s.approvers.List(ctx)
			if err != nil {
				return err
			}
			if i := slices.IndexFunc(list, func(a approval.Approver) bool { return a.UserID == ap.UserID }); i >= 0 {
				ap.UI, ap.UICritical = list[i].UI, list[i].UICritical
			}
			return s.approvers.Put(ctx, ap, localAdmin)
		})
	case len(args) == 1 && args[0] == "list":
		return withState(ctx, c, func(s *state) error {
			list, err := s.approvers.List(ctx)
			for _, ap := range list {
				fmt.Fprintf(c.Env.Stdout, "%s\t%s\t%s\t%s\n", ap.UserID, c.devicesText(ap.Devices), languageText(ap.Language), uiText(ap))
			}
			return err
		})
	case len(args) == 2 && args[0] == "remove":
		return withState(ctx, c, func(s *state) error { return s.approvers.Remove(ctx, args[1], localAdmin) })
	default:
		return usageError(c, "approver needs add USER_ID NOTIFY_SERVICE[:no-critical][,…] [de|en], list or remove USER_ID")
	}
}

// refusalOf is why the adapter refuses a channel, for the person at the terminal: only the
// adapter knows what the platform's devices are called.
func refusalOf(err error) string {
	return strings.TrimPrefix(fitForLog(err).Error(), platform.ErrInvalidChannel.Error()+": ")
}

// noCritical marks a device without critical requests (Mac app, Android: no unlocking).
const noCritical = ":no-critical"

// phone is the push channel of the platform with the address service.
func (c CommandLine) phone(service string) platform.Channel {
	return platform.Channel{Adapter: c.Adapter, Kind: platform.ChannelPush, Address: service}
}

// parseDevices reads SERVICE[:no-critical],… as phones of the platform; anything else is
// left for the validation to refuse.
func (c CommandLine) parseDevices(arg string) []approval.Device {
	var out []approval.Device
	for _, part := range strings.Split(arg, ",") {
		service, without := strings.CutSuffix(part, noCritical)
		out = append(out, approval.Device{Channel: c.phone(service), Critical: !without})
	}
	return out
}

func (c CommandLine) devicesText(devices []approval.Device) string {
	if len(devices) == 0 {
		return "-"
	}
	out := make([]string, len(devices))
	for i, d := range devices {
		out[i] = "notify." + d.Channel.Address
		if !platform.SameDevice(d.Channel, c.phone(d.Channel.Address)) {
			out[i] = d.Channel.Adapter + "/" + string(d.Channel.Kind) + "/" + d.Channel.Address
		}
		if !d.Critical {
			out[i] += noCritical
		}
	}
	return strings.Join(out, ",")
}

func languageText(lang string) string {
	if lang == "" {
		return "household"
	}
	return lang
}

func uiText(ap approval.Approver) string {
	switch {
	case ap.UICritical:
		return "ui+critical"
	case ap.UI:
		return "ui"
	}
	return "-"
}

func mandateCommand(ctx context.Context, c CommandLine, args []string) int {
	if len(args) == 0 {
		return usageError(c, "mandate needs a subcommand")
	}
	switch args[0] {
	case "import":
		if len(args) != 2 {
			return usageError(c, "mandate import needs FILE or -")
		}
		return withState(ctx, c, func(s *state) error {
			doc, err := readDocument(c, args[1])
			if err != nil {
				return err
			}
			info, err := s.mandates.Put(ctx, doc, localAdmin)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.Env.Stdout, "id=%s\nclient_id=%s\ndigest=%s\n", info.ID, info.ClientID, info.Digest)
			return nil
		})
	case "list":
		return withState(ctx, c, func(s *state) error {
			list, err := s.mandates.List(ctx)
			for _, m := range list {
				fmt.Fprintf(c.Env.Stdout, "%s\t%s\t%s\t%s\n", m.ID, listStatus(m.Status, m.RemovedAt), m.ClientID, m.Digest)
			}
			return err
		})
	case "remove":
		if len(args) != 2 || strings.HasPrefix(args[1], "-") {
			return usageError(c, "mandate remove needs ID")
		}
		return withState(ctx, c, func(s *state) error {
			if err := s.removal().RemoveMandate(ctx, args[1], localAdmin); err != nil {
				return err
			}
			fmt.Fprintln(c.Env.Stdout, "removed mandate", args[1])
			return nil
		})
	case "revoke":
		if len(args) != 2 {
			return usageError(c, "mandate revoke needs ID")
		}
		return withState(ctx, c, func(s *state) error { return s.mandates.Revoke(ctx, args[1], localAdmin) })
	case "check":
		if len(args) != 1 {
			return usageError(c, "mandate check takes no arguments")
		}
		return withState(ctx, c, func(s *state) error { return checkMandates(ctx, c, s) })
	case "template":
		return templateCommand(ctx, c, args[1:])
	default:
		return usageError(c, fmt.Sprintf("unknown mandate subcommand %q", args[0]))
	}
}

// templateCommand manages the mandate templates a human picks from when admitting an
// agent.
func templateCommand(ctx context.Context, c CommandLine, args []string) int {
	switch {
	case len(args) == 3 && args[0] == "import":
		return withState(ctx, c, func(s *state) error {
			doc, err := readDocument(c, args[2])
			if err != nil {
				return err
			}
			return s.admission.PutTemplate(ctx, args[1], doc, localAdmin)
		})
	case len(args) == 1 && args[0] == "list":
		return withState(ctx, c, func(s *state) error {
			list, err := s.admission.Templates(ctx)
			for _, t := range list {
				switch {
				case t.Builtin && t.Hidden:
					fmt.Fprintf(c.Env.Stdout, "%s\tbase template, hidden\n", t.Name)
				case t.Builtin:
					fmt.Fprintf(c.Env.Stdout, "%s\tbase template\n", t.Name)
				default:
					fmt.Fprintf(c.Env.Stdout, "%s\t%s\t%s\n", t.Name, t.CreatedAt.Format(time.RFC3339), t.CreatedBy)
				}
			}
			return err
		})
	case len(args) == 2 && args[0] == "remove":
		return withState(ctx, c, func(s *state) error { return s.admission.RemoveTemplate(ctx, args[1], localAdmin) })
	default:
		return usageError(c, "mandate template needs import NAME FILE|-, list or remove NAME")
	}
}

// readDocument reads a mandate from a file or stdin, at most one byte more than the
// size limit so that the evaluator reports an oversized mandate.
func readDocument(c CommandLine, name string) ([]byte, error) {
	r := c.Env.Stdin
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	return io.ReadAll(io.LimitReader(r, evaluator.MaxMandateBytes+1))
}

// verifyAudit prints the verification of the audit log. A deleted beginning that no
// verified checkpoint covers fails it: the log.truncated entry needs no key.
func verifyAudit(ctx context.Context, c CommandLine, s *state) error {
	r, err := s.log.Verify(ctx)
	if err != nil {
		return err
	}
	switch {
	case r.Truncation == audit.TruncationUnanchored:
		fmt.Fprintf(c.Env.Stdout, "audit log beginning deleted without a verified checkpoint\nfirst_seq=%d\ntruncation=%s\n", r.FirstSeq, r.Truncation)
		return errBrokenLog
	case !r.Valid:
		fmt.Fprintf(c.Env.Stdout, "audit log broken at seq %d (entry %d)\n", r.BrokenAt, r.Index+1)
		if r.Truncation != "" {
			fmt.Fprintf(c.Env.Stdout, "first_seq=%d\ntruncation=%s\n", r.FirstSeq, r.Truncation)
		}
		return errBrokenLog
	}
	fmt.Fprintln(c.Env.Stdout, "audit log valid")
	// Entries after the last checkpoint are consistent but not anchored.
	fmt.Fprintf(c.Env.Stdout, "entries=%d\nanchored_up_to=%d\nfirst_seq=%d\ntruncation=%s\n",
		r.Entries, r.AnchoredSeq, r.FirstSeq, r.Truncation)
	if s.signer != nil {
		fmt.Fprintf(c.Env.Stdout, "log_id=%s\n", s.signer.LogID)
	}
	return nil
}

// errNoKey: before serve first started there is no key for the checkpoints.
var errNoKey = errors.New("no audit checkpoint key yet: home-mandate serve creates it on its first start")

func auditCommand(ctx context.Context, c CommandLine, args []string) int {
	if len(args) != 1 {
		return usageError(c, "audit needs verify, export, key or accept-clock")
	}
	switch args[0] {
	case "verify":
		return withState(ctx, c, func(s *state) error { return verifyAudit(ctx, c, s) })
	case "key":
		// The public key and the log ID belong outside the device: with them, anyone can
		// verify an exported log and its checkpoints (SPEC-v0 section 9.5).
		return withState(ctx, c, func(s *state) error {
			if s.signer == nil {
				return errNoKey
			}
			set, err := jws.MarshalJWKS(jws.Keys{s.signer.KeyID: s.signer.Key.Public()})
			if err != nil {
				return err
			}
			fmt.Fprintf(c.Env.Stdout, "log_id=%s\n%s\n", s.signer.LogID, set)
			return nil
		})
	case "export":
		return withState(ctx, c, func(s *state) error { return s.log.ExportRecorded(ctx, c.Env.Stdout, localAdmin) })
	case "accept-clock":
		// After the clock ran ahead by mistake and was corrected, the entries with future
		// times would stop every decision (SPEC-v0 section 11.4) until that time.
		return withState(ctx, c, func(s *state) error {
			seq, latest, err := s.log.AcceptClock(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.Env.Stdout, "entries up to seq %d (latest time %s) no longer count for the clock check\n", seq, latest)
			return nil
		})
	default:
		return usageError(c, fmt.Sprintf("unknown audit subcommand %q", args[0]))
	}
}

// errInvalidStored makes "mandate check" end with a failure after it listed the findings.
var errInvalidStored = errors.New("stored mandates or templates are not valid")

// checkMandates lists the stored mandates and templates that the evaluator of this
// version does not accept. Run it with the new binary before an update goes live: an
// invalid mandate denies every request of its agent.
func checkMandates(ctx context.Context, c CommandLine, s *state) error {
	mandates, err := s.mandates.Invalid(ctx)
	if err != nil {
		return err
	}
	templates, err := s.admission.InvalidTemplates(ctx)
	if err != nil {
		return err
	}
	for _, m := range mandates {
		fmt.Fprintf(c.Env.Stdout, "mandate\t%s\t%s\t%s\t%s\n", m.ID, m.Status, m.ClientID, m.Problem)
	}
	for _, t := range templates {
		fmt.Fprintf(c.Env.Stdout, "template\t%s\t%s\n", t.Name, t.Problem)
	}
	if len(mandates)+len(templates) > 0 {
		return errInvalidStored
	}
	fmt.Fprintln(c.Env.Stdout, "ok")
	return nil
}
