# Test strategy

Home-Mandate can open doors. Therefore: **no code without a test, no security feature without
a negative test, no release without green end-to-end tests.**

## 1. Levels

| Level | Tool | Runs | Purpose |
|---|---|---|---|
| Unit | `go test`, table-driven | every push to a branch | Every function, every branch |
| Golden files | Every audit entry the gateway writes and every answer an agent gets (`tools/list` included), stored in `internal/mcp/testdata/golden`; `go test ./internal/mcp -run Golden -update` rewrites them | every push to a branch | A change of what agents and the log see is deliberate: it shows as a diff in the pull request |
| Static analysis and secrets | `go vet`, staticcheck, `make secrets` (gitleaks over the whole history) | every push to a branch; the secret scan for every change | No known bug pattern, no secret in any commit |
| Boundaries | `internal/boundary`: the imports of every Go file against the rules in ARCHITECTURE.md, section 3, "Boundaries" | every push to a branch | The core does not grow new ties to the Home Assistant adapter; `platform` stays free of both |
| Conformance | Cases from `home-mandate/spec` (embedded in the Go module) against our own PDP; `mandate-conformance` against `tools/conformance` (process binding: classes evaluator, selection, audit, audit-anchored; HTTP binding: class pdp), `make conformance` | every pull request (Go cases: every push); every release attaches both reports with build provenance (`conformance-report.yml`) | Evaluation and selection exactly per specification, through Home-Mandate's own decision path |
| Negative | Own test cases per package, catalog in section 4 | every push to a branch | Attacks and invalid input are rejected |
| Fuzzing | `go test -fuzz`, `make fuzz`, one target per parser of input from outside (below) | every pull request 15 s per target, after the inputs earlier runs found (the corpus); Wednesday and Saturday 10 min per target, which grows the corpus; every release candidate 20 min per target | No panic, no 5xx, unknown input becomes `deny`, a refusal changes nothing |
| Integration | Real HA instance in a container | every pull request that touches the gateway | HA client, catalog, service calls |
| End to end | MCP client + OAuth + HA container, UI with Playwright | every pull request that touches the gateway, for the UI alone the two scenarios with a browser; every release candidate against its published image, with an update from the previous version | Complete flows from the perspective of agent and human |
| UI unit | Vitest + Svelte Testing Library | every push to a branch | Components, form logic, formatting |
| i18n | Own checks in CI (section 5) | every push to a branch | No missing, orphaned or broken translations |
| Mutation | gremlins, `make mutation`, the security-relevant packages in `MUTATION_PKGS` (Makefile); the evaluator of `home-mandate/spec` in the specification's own release gate | every Sunday (`scheduled.yml`); every release candidate, in its release gate | Tests detect deliberately injected faults: at least 90 % of the covered mutants killed per package |

All Go tests run with `-race`.

Everything is checked before the merge: a push to a branch runs the unit stage, a pull
request against main additionally the conformance run, short fuzzing, the image, E2E and
Playwright. main takes squash-merged pull requests only, up to date and with every required
check green, so nothing runs after the merge.

A job runs only if the change touches its scope: `.github/scope.rules` says which files belong
to the gateway (`go`), to the UI (`web`), to both or to neither. A change to the changelog
runs no test, a change to the UI alone runs the UI's checks, the browser tests and the two
E2E scenarios that drive a browser. A file without a rule runs everything. A skipped job
counts as passed.

Independent of changes, `govulncheck` and `pnpm audit` run every night, and every job runs
on main if main changed, so a rule that skips too much shows the next morning. Fuzzing for
the corpus runs twice a week. A failure opens an issue.

Fuzz targets (`FUZZ_TARGETS` in the Makefile; a new parser of input from outside gets one):

| Target | Input from outside | Checked besides "no panic" |
|---|---|---|
| `internal/hass:FuzzDecodeMessage` | Messages of Home Assistant's WebSocket API | Only typed messages, results and events with an ID |
| `internal/hass:FuzzCoverCategory` | The class of a cover in the entity registry (`device_class`, `original_device_class`, with or without an entry) and in its state | The cover is `cover` only if its registry class is one of the seven listed, else `gate`; a later `state_changed` event with any class changes nothing |
| `platform:FuzzSnapshot` | A snapshot of the directory as an adapter sends it | What the core keeps is valid, sorted, every ID and identity once, and unchanged by a second check; every resource is kept or rejected |
| `platform:FuzzApply` | An update of the directory after any snapshot | An update that is taken yields its revision, every changed resource as sent, none it removed, every other one of the snapshot, each ID once, and the states of the snapshot but those of removed resources |
| `platform:FuzzStates` | States as an adapter sends them, in a snapshot and as a state update | A state is kept only for a kept resource, each ID once, sorted; every kept reading has a known name of its category, its kind, a finite number, text and unit within the limits, a value exactly when its quality is not unknown; kept caps name only actions of the category, within the limits; a second check keeps it all, and `CheckStates` keeps the same |
| `platform:FuzzCommand` | A command as it reaches the contract, and an adapter's answer to it | A command `CheckCommand` takes comes back from JSON the same, its deadline at the same instant and its numbers bit for bit, and is taken again; `Dispatch` hands it to an adapter with the same values (-0 made 0) and gives back what `Interpret` makes of the answer; `Interpret` gives a known outcome and a detail of valid UTF-8 within the limit without control or format characters |
| `internal/catalog:FuzzEvents` | State and registry events of Home Assistant, malformed events, events during a fetch and reconnects, through the Home Assistant adapter and JSON | Whenever the catalog is ready it equals a fresh full sync of the same house, except for devices whose entity the directory has not seen yet (denied until the fetch the adapter requested) and unlisted areas that only such devices, or only removed ones, are in; after that fetch it equals it exactly; every listed device can be looked up, no other |
| `internal/catalog:FuzzDirectory` | Snapshots, updates and statuses of any adapter, valid or not, with state changes between | The answers follow `platform.Check` and `Apply`; the catalog equals a fresh one given only the last snapshot it took, and is ready exactly when that snapshot covers the status and nothing was refused since |
| `internal/mcp:FuzzGatewayRequest` | Any body posted to the MCP endpoint, with and without the agent's token | No 5xx; Home Assistant is called only for what the mandate allows, never without a token |
| `internal/mcp:FuzzToolArguments` | Arguments of `perform_action` for every action of the vocabulary and temperature unit | Defined errors only; only declared parameters reach the call; the executed value is the evaluated value |
| `internal/mcp:FuzzStateEquivalence` | Any state of Home Assistant (entity domain, category, state, attributes as JSON) | The core on the state the adapter sends (`hass.StateOf`, `platform.CheckStates`) decides as the code before #238 step 2b did on the state of Home Assistant (a copy in `support_test.go`): `get_state`, the state shown, the state check at the execution, what the device can do, for every action and form of a call. Excepted are only states outside the contract's types and limits (`acceptedDifference`), which Home Assistant does not send |
| `internal/mcp:FuzzFingerprint` | Two sets of parameters of `perform_action` for the same entity, category, action and temperature unit | The fingerprint of commands is equal exactly when the digest of the service call before #238 step 3b was (a frozen copy in `oldcall_test.go`), empty exactly when it was; the core refuses the same parameters as before, with the same error |
| `cmd/home-mandate:FuzzCommandEquivalence` | Category, action (also unknown ones), parameters as JSON and temperature unit of `perform_action` | `mcp.CommandFor` carried out by `hass.Executor` makes exactly the service call the core made before #238 step 3b (a frozen copy in `oldcall_test.go`), as the client sends it; refused exactly when it was, with the same error |
| `internal/approval:FuzzHandleEvent` | Data and user of `mobile_app_notification_action` and `_cleared` events | A request ends only on its exact nonce; only an approver's approve approves |
| `internal/api:FuzzWriteRequests` | JSON bodies of every API route that reads one (mandates, templates, approvers, approval answers, settings, pairing …) and the audit query | No 5xx but `unavailable`; errors are defined codes; a refusal writes nothing to the audit log |
| `internal/pdp:FuzzEvaluationEndpoint` | AuthZEN requests to the PDP endpoint | 400 or a well-formed decision; other subjects, households and unknown devices are `deny`; deterministic |
| `internal/oauth:FuzzEndpoints` | Queries and forms of authorize, callback, consent, token, device authorization and pairing | No 5xx; OAuth JSON errors; redirects only to the sign-in, a registered redirect URI or the server itself; no agent admitted |
| `internal/oauth:FuzzClientMetadata` | Client ID Metadata Documents (fetched from the internet) | `invalid_client` or a client with safe redirect URIs and a showable name |
| `internal/ctwatch:FuzzParseCert` | Certificates and precertificates from Cert Spotter and crt.sh | `ErrCert`, or a certificate whose digest is stable and whose key digest and names are its own |
| `internal/dpop:FuzzParseProof` | `DPoP` proof headers at the token endpoint and `/mcp` | `ErrNoProof` or `ErrInvalidProof`; accepted only if signed by a test key |
| `internal/agent:FuzzTokens` | Bearer and refresh tokens | Only the issued token authenticates, only for its resource; a wrong refresh token changes nothing |
| `internal/mandate:FuzzPut` | Mandate documents (editor, import) | Defined errors; a refusal writes nothing; what is stored is what decisions use |
| `internal/config:FuzzAppOptions` | The app's `options.json` | `ErrInvalid`, or certificate paths in `/ssl` and URLs that are origins |
| `internal/untrusted:FuzzClean` | Names and reasons chosen by agents and entities | Valid UTF-8 within the limit, nothing hidden, idempotent |

Inputs that once failed stay in the package's `testdata/fuzz` and run with every `go test`.

## 2. Coverage thresholds (CI fails if not met)

| Scope | Line coverage |
|---|---|
| `home-mandate/spec/evaluator`, `internal/pdp`, `internal/oauth`, `internal/approval`, `internal/audit`, `internal/api`, `internal/dpop`, `internal/ctwatch` | ≥ 95 % |
| Other Go packages | ≥ 85 % |
| `web/src/lib` (logic, excluding pure presentation) | ≥ 85 % |
| Mutation score `home-mandate/spec/evaluator` | ≥ 90 % killed mutants |

Coverage is a lower bound, not a goal. Every decision branch (`allow`, `ask`, `deny`,
protection class, expired, not yet valid) needs its own named test.

## 3. End-to-end environment

- **Home Assistant** as a container (official image, fixed version) with a prepared
  configuration. The built-in `demo` integration provides lights, locks, cameras, alarm panel
  and climate without real hardware.
- **Test users** in HA: `admin-approver` (admin, approver), `admin-other` (admin, not an
  approver), `user-plain` (not an admin).
- **Home-Mandate** as a container from the release image, not from source, so that the shipped
  artifact is tested. It runs without root, as container mode should, as the user running
  the tests (rootless Podman: `keep-id`), on a data directory of the host; only a test run
  by root keeps it root. Home Assistant and the stand-ins run as root.
- **Agent** = test client based on the official MCP Go SDK, going through real OAuth flows.
- **Approval requests:** sent to `notify.mobile_app_e2e_phone`, a `command_line` notify service that stands in for the Companion App; the answer is fired as a
  `mobile_app_notification_action` event via the HA API with the respective test user, so
  that `context.user_id` is set for real.
- **UI:** Playwright against the UI (mandate editor, emergency stop, revoke agent), every UI
  scenario in German **and** English, embedded under a random Ingress path so that relative
  paths and hash routing are verified.
- **Sign-in, consent and pairing pages in a real browser** (`web/e2e-live/oauth.spec.ts`,
  started by `e2e/oauth_test.go`, `make e2e-ui`): Chromium drives the authorization server's
  pages against the release image in German and English, with Home Assistant's real login
  page; Go HTTP clients set request headers themselves and miss what browsers do. The spec
  also plays the agent: it reads the metadata, starts the Authorization Code flow with PKCE
  and a loopback redirect, exchanges the code and calls the MCP endpoint; and it pairs by
  code, entered in the browser, and polls for the tokens. The client ID metadata document
  comes from a test-only server (`tools/cimdserver`) on port 443 in an internal test network
  of its own, in a subnet the gateway's address rules do not reserve, with a certificate of
  the test CA that the gateway trusts through `SSL_CERT_FILE` in the test run only: the
  release image keeps refusing private addresses and is not changed for the test. Every
  test fails on a CSP violation, a console or page error on the gateway's pages, or a page
  of ours without its policy.
- **UI screen sweep** (`web/e2e/sweep.spec.ts`): every screen and state (empty household, all
  banners, emergency stop sheet, no access, start-up error, long and bidi names) in light and
  dark, left-to-right and right-to-left (`dir=rtl` forced, no RTL language yet), at 375 and
  1280 px, in German, English and the pseudo-localized build. Each variant fails on: horizontal
  page scrolling, content clipped without an ellipsis or line clamp, text outside the
  viewport, any WCAG 2.2 A/AA violation found by axe. Two opposite variants are also walked
  with the Tab key only: every stop needs a visible focus indicator and must not be hidden,
  covered or inside inert content. The helpers have their own tests
  (`web/e2e/sweep-helpers.spec.ts`), so a green sweep cannot come from a check that finds nothing.
- **Unsaved changes in the editors** (`web/e2e/unsaved.spec.ts`, de, en and pseudo): after
  "Done" a changed rule says that it is not saved yet and the live region says it too; the
  save bar sits at the bottom of the viewport at 375 and 1280 px and the end of the page
  stays reachable above it; an edit left earlier comes back with a warning; saving
  ends bar and hint with a new version; reloading with unsaved changes (mandate and
  template) brings up the browser's prompt, after saving it does not. The sweep has these
  states as screens of their own.
- **Save bar on scrolled pages** (`web/e2e/savebar.spec.ts`, de, en and pseudo, at 1280×800,
  1440×900 and 375×812, mandate and template editor): scrolled to the middle, a change makes
  the bar appear without moving the page or the focus; the bar's bottom is the viewport's
  bottom; the focused element and every keyboard stop stay uncovered; at the very end the
  last rule lies above the bar; saving removes it without a jump.
  At 320 px (mandate, own and base template, both directions) the longer save labels
  ("Review and save", "Review and save now", issue #37) in the header, the rule's hint and
  the bar stay inside the viewport, nothing is clipped, and axe finds nothing.
- **First day of the week** (`web/e2e/weekdays.spec.ts`, de, en and pseudo, issue #43): in a
  household in the US the weekday picker of the rule form starts on Sunday and Sunday to
  Tuesday reads as a range; in a household in Germany both start on Monday; Settings → Home
  Assistant connection names the country. The sweep has the US household's rule form and
  settings as screens of their own.
- **Colour scheme switch** (`web/e2e/theme.spec.ts`, de, en and pseudo): the header switch
  changes the scheme at once and the choice survives a reload; blocked storage or an unknown
  stored value falls back to the system scheme; at 375 px the compact switch sits next to the
  emergency stop without overflow; the main screens keep WCAG 2.2 AA with the scheme forced
  against the opposite system scheme. `web/src/lib/tokens/tokens.test.ts` keeps forced and
  system dark tokens equal and checks the contrast of the token pairs in both schemes.
- Start and teardown via `docker compose` or Podman; every test run starts from a fresh state.

### Mandatory E2E scenarios

1. Pair an agent via code, choose mandate "voice assistant", switch a light → executed, logged.
2. Open door → approval request → `admin-approver` confirms → executed.
3. Open door → approval request → no answer → after `HM_APPROVAL_WAIT` (5 s in the E2E run) a pending result, NOT executed; `approval_status` then gives the denial after the timeout, door stays closed.
4. Open door → answer from `admin-other` → discarded, denied, audit entry "invalid approval".
5. Request camera → denied, camera does not appear in `list_devices`.
6. Revoke agent in the UI → next request with the old token denied.
7. Emergency stop → all agents blocked immediately; lifting it → only newly issued tokens work;
   the agent signs in again and the administrator reconnects it to its existing entry → same
   client ID and mandate, `agent.reconnected` in the log (needs the specification with the
   event, v0.1.0-alpha.3).
8. Exceed the rate limit → refusal from request n+1, logged.
9. Mandate with a time window: request outside of it → denied. There is no test clock in
   the release image (it would be a security-relevant switch, decision U5): the test computes
   the household's local time and sets a window that does not hold now (now + 2 h to + 3 h,
   across midnight handled). The boundaries (midnight, DST change) are unit tests of
   `home-mandate/spec` and `internal/pdp`.
10. `user-plain` tries to admit an agent → denied.
11. Restart Home-Mandate → mandates, agents and audit log unchanged, audit chain valid.
12. HA unreachable → requests denied with a clear error, no queue that executes later.
13. Two agents ask to open the garage door (demo cover), both confirmed → it opens once, the
    request shows "(closed)", the second confirmation is `failed: already_in_state` (SPEC-v0
    11.1 item 10, `TestScenarioGarageDoorOpensOnce`).
14. Update with existing data (`make e2e-update FROM=<image> TO=<image>`, for every release
    candidate, skipped otherwise): the previous version pairs an agent, stores its mandate and
    logs a read; the new version starts on the same data → agents, mandates and the agent's
    token unchanged, every mandate still parses, audit log valid and keeps all entries, the
    agent reads again (`TestUpdateKeepsAgentsMandatesAndLog`).
15. What a household would check by hand after an update (`e2e/household_test.go`), on a light
    that only these tests use: the agent switches it, not during the emergency stop, and again
    once the stop is lifted (`TestHouseholdSwitchesAroundAnEmergencyStop`); the approver says
    yes => switched, then no => `denied: approval_rejected`, unchanged
    (`TestHouseholdApproverSaysYesThenNo`); the light is marked critical while the request
    waits, then approved => `denied: approval_stale`, unchanged, and the history of approvals
    and the page of the request give the reason (`TestHouseholdDeviceBecomesCriticalWhileARequestWaits`); Home Assistant
    restarts => the agent switches again without signing in
    (`TestHouseholdSwitchesAfterHomeAssistantRestarts`).

## 4. Negative test catalog

Every line is at least one test. New attack ideas are added here before they are fixed.

**Mandate and evaluation**
- Mandate violates the schema (unknown fields, `default: allow`, `any` with other fields) → rejected when saving
- Action does not fit the category (`unlock` on `light`) → rejected when saving
- Unknown category or entity at runtime → `deny`
- Empty mandate, mandate without rules → everything `deny`
- Time window across midnight, boundaries 00:00 and 23:59, DST change (2026-10-25) → correct
- Critical action with `allow` without `allow_critical` → `ask`
- Edited mandate based on a version that is no longer the current one, or of a revoked mandate → refused as a conflict, nothing stored
- Edited mandate with an `allow_critical` rule that is new, changed in any field or renamed, without the separate confirmation → refused, nothing stored; an unchanged rule needs no new confirmation
- Version that restores an earlier one → stored as a new version with the next number and the next `version` (SPEC-v0 section 3.5), so its digest differs; versions are addressed by number
- Older version offered again with its own `version` (rollback), also after a revocation → refused; a mandate of another `issuer` → refused; a mandate stored before versions existed → still evaluated, its next change gets version 1
- Agent whose only mandate is revoked, or whose agent is revoked → `no_mandate` (revoked mandates are no candidates, SPEC-v0 section 4.3)
- Stored version that no longer parses after a stricter specification, or whose content no longer has its digest (changed in the database) → `invalid_mandate`, never evaluated; `home-mandate mandate check` lists it
- Entity in a spelling the directory does not have (`Lock.keller` for `lock.keller`) → `unknown_resource`
- Rule that names a device together with a category the device does not have → refused when saving (mandate and template); a device the directory does not know → stored and reported as a stale reference
- Parameter that is no integer in the unit of the vocabulary (volume 0.335, 21.555 °C, 70.005 °F) → `invalid_params` naming the parameter before the decision, also under a rule without a limit, `not_found` for a device the agent may not read, logged as `failed` / `invalid_params`; binary noise (0.29) → accepted, the canonical value is evaluated and sent; a temperature while the household's unit is unknown → `unavailable`, never checked as °C; a call that sets one quantity through two fields (`brightness` and `brightness_pct`) → refused; what is executed is exactly the evaluated value (`mcp.TestRequestParameters`, `mcp.TestParameterValuesTheUnitCannotExpress`, `mcp.TestUnknownTemperatureUnitIsUnavailable`)
- Temperature in a °F household (spec #21 part B) → evaluated as `temperature_f` only, never converted; a limit in °F applies, a limit in °C never matches there (and the other way round); the range follows the unit (101 °F accepted, 101 °C refused); the editor offers limits only in the household's unit, none while it is unknown, and flags a limit in the other unit ; the agent learns its own limits in its units (`list_my_permissions`, where an action allowed only within limits used to be missing, and the `no_match` refusal), a limit in the other unit never, and `get_state` names a climate device's temperature unit ; a renamed entity whose former ID a mandate still names gets no limits, as the former's rules can be stricter (`mcp.TestAgentLearnsItsLimits`, `mcp.TestGetStateNamesTheTemperatureUnit`, `pdp.TestSnapshotLimits`, `pdp.TestSnapshotLimitsOfARenamedEntity`); the unit is read once per call, a temperature confirmed in one unit is not executed once the household uses the other (`failed` / `temperature_unit_changed`, `unavailable`), and the approver sees the unit with the value (`mcp.TestTemperatureUnitChangedWhileTheHumanDecides`, `mcp.TestFahrenheitLimit`, `mcp.TestTemperatureRangePerUnit`, `mcp.TestRequestParameters`, `limits.test.ts`, `MandateEditor.test.ts`)
- Limits on a `deny` or `ask` rule, on "all actions" or on an action without that value → refused when saving; the editor reports them and never drops them silently (that would widen an allow)

**Resource directory**
- Entity renamed in Home Assistant (found by its registry ID, the resource's identity, when the snapshot arrives, also after an outage) => never rewritten on its own; for a mandate that names the former ID the stricter of both evaluations wins until a human takes the rename over or dismisses it (a broad allow rule does not slip past a deny or ask rule on the former ID); the mandate list offers both, the editor says so; the edit in progress is kept
- Taking a rename over with a rule that allows critical actions without approval → refused without the separate confirmation, no mandate changed; dismissing asks inline first; a rename to a device whose category does not fit the rule → refused; a rename back undoes the rename; a rename that cannot be stored stays in force in memory
- Renamed entity that was marked critical → the mark moves to the new ID, the old ID keeps it; a failed move is logged as an error
- Identity or ID with a space, control character or more than 255 characters => no rename found; at most 1000 renames are kept between two snapshots (`catalog.TestRegistryIDsFindRenamesAfterAnOutage`, `catalog.TestRenamesAreBounded`)
- Area removed → rules on it reported like a renamed device; `deny` or `ask` rule that names only an area → the editor says that a device moved elsewhere leaves it
- Device leaves or enters an area or floor that a rule of an active mandate names (also during an outage, also a new device) → listed with the affected mandates until a human marks it as seen; dismissing names the areas that were shown, a later move is a conflict; a move back or between areas no rule names is not shown (`catalog.TestMovesAreFoundKeptAndUndone`, `catalog.TestAMoveIsDismissedOnlyAsSeen`, `api.TestAreaMovesAreListedAndDismissed`)
- Area and floor with the same ID => different areas (`floor:` always); floor ID longer than 58 characters => shortened stably to 64, distinct from every other (`catalog.TestAreasIncludeTheFloorOfTheArea`, `hass.TestLongFloorIDsAreShortenedStably`)
- Audit mode: a deny by the rules executed and logged with `enforced: false`, the agent sees an allow in answers and lists; a critical action stays denied (`mcp.TestAuditModeExecutesDeniesSilently`)
- Audit mode with a deny rule and an `ask` rule matching the same request (SPEC-v0 `v0.1.0-rc.4`, `confirm: true`): the approvers are asked with the approval settings of the `ask`, the push and the approval card name the rule that would deny, the agent sees an `ask` and nothing of the deny; executed only after the approval, rejected, timed out or without an approver not executed, the entry with `confirm: true` verifies (`mcp.TestAuditModeAsksBeforeADenyThatAnAskRuleMatches`, `mcp.TestAuditModeConfirmationRefused`, `mcp.TestAuditModeConfirmationWithoutApprovals`, `approval.TestNotificationSaysTheMandateWouldDeny`, `api.TestOpenApprovalSaysTheMandateWouldDeny`, `RequestCard.test.ts`)
- Evaluated again after the confirmation: a confirmed deny with `confirm: true` runs on `allow`, `ask` or again such a deny, and is denied by the mandate with the confirmed evaluation on any other deny (the device marked critical meanwhile); a confirmed `ask` is denied by a deny that is not enforced (`mcp.TestAuditModeEvaluatedAgainAfterTheConfirmation`, `mcp.TestExecutableAfterTheConfirmation`); a former ID's `ask` wins over a deny that is not enforced (`pdp.TestRulesOnAFormerIDInAuditMode`); the AuthZEN response carries `confirm: true` with the approval settings (`pdp.TestConformanceCasesOverHTTP`, `pdp.TestSelectionCasesOverHTTP`)
- Audit mode switched on → waits; confirming another digest → `conflict`; a new version, a revocation or a discard ends the proposal; a new mandate in audit mode → refused; switching off → at once (`mandate.TestAuditModeWaitsForTheConfirmationOfItsDigest`, `mandate.TestAProposalEnds`, `mandate.TestANewMandateInAuditModeIsRefused`, `api.TestAuditModeIsProposedConfirmedAndTold`, `api.TestAProposalCanBeDiscarded`)
- Approvers of the mandate notified when audit mode is proposed and when it takes effect (`api.TestAuditModeIsProposedConfirmedAndTold`)
- Every proposal recorded with `mandate.proposed`, every end other than the confirmation with `mandate.discarded` and its cause (superseded by another proposal or version, rejected, revoked), the log verifies (`mandate.TestProposalsAreRecorded`); a proposal expires 24 hours after it was made, recorded with `expired`, and cannot be confirmed afterwards (`mandate.TestAProposalExpires`); the proposer cannot confirm while another administrator exists, Home-Mandate's own user not counted, alone they can (`mandate.TestTheProposerConfirmsOnlyWhenAlone`, `api.TestAuditModeIsProposedConfirmedAndTold`)
- A mandate in audit mode names no limits, neither in `list_my_permissions` nor in a refusal (`mcp.TestAuditModeNamesNoLimits`)
- Members of spec v0.2 → a rule's own `valid_from`/`expires`, `conditions.dates` and `none_of` are evaluated by the reference evaluator and by the UI's evaluation on every case of the specification (`evaluate.test.ts`), checked in a draft (`check.test.ts`) and named to the agent as excluded values (`mcp.TestAgentLearnsItsExcludedValues`, `limits.test.ts`); a mandate or template whose rule has `limits` of its own is refused while they are not enforced (`mandate.TestPutRefusesRuleLimitsUntilTheyAreEnforced`, `admission.TestPutTemplateRejects`); E2E `TestMembersOfSpecV02AgainstHomeAssistant` and `TestRuleLimitsAreRefusedUntilEnforced` against the release image and Home Assistant: 25 °C excluded with `none_of` is refused and named, 21 °C reaches the demo heat pump, a rule that expired and one for past dates allow nothing, and the CLI refuses a template with rule limits
- audit/v1 (SPEC-v0 sections 9 and 14) → new entries are of version 1; a log of version 0 moves on after a checkpoint of version 0 as its last entry before the first of version 1, without a key directly, and a checkpoint due at the move is that one (`audit.TestTheFirstEntryOfVersion1FollowsACheckpointOfVersion0`, `audit.TestWithoutCheckpointsTheLogMovesOnDirectly`, `audit.TestACheckpointRightAfterTheMoveIsTheOneOfVersion0`); every event Home-Mandate writes is checked against the schema with the reference verifier (`audit.TestEveryEventIsSchemaValidAndChained`); `auth.rejected` names its reason at every place that writes it (`agent.TestAuthenticateRejects`, `agent.TestAuthenticateNamesTheReason`, `mcp.TestBoundTokensNeedAProofOfTheirKey`, `oauth.TestNonAdminCannotAdmit`, `oauth.TestPairingBruteForce`); `agent.bound` once per new key, `credentials.withdrawn` with the emergency stop, after a reused refresh token and when binding ends unbound tokens, nothing when no token is left (`agent.TestBindBindsTheFamilyAndTheAgent`, `agent.TestABoundAgentGetsNoBearerTokens`, `agent.TestRefreshTokenReuseRevokesTheWholeChain`, `agent.TestWithdrawAllTokens`, `agent.TestWithdrawingNoTokensRecordsNothing`); `cert.unexpected` once per certificate and status, `cert.acknowledged`, `ct.status` ok/limited/unavailable at every change and not before a verdict (`ctwatch.TestUnexpectedCertificatesAreRecordedOncePerStatus`, `ctwatch.TestAnAcknowledgementIsRecorded`, `ctwatch.TestTheStateOfMonitoringIsRecordedWhenItChanges`); `config.changed` from the last recorded value on, the first one taken as it is, one entry per trusted proxy, a value the log cannot record keeps the old one (`audit.TestSettingsAreRecordedWhenTheyChange`, `audit.TestASettingThatCannotBeRecordedStaysAsItWas`, `audit.TestTrustedProxiesAreRecordedOneByOne`, `cmd/home-mandate.TestSettingsOfTheConfigurationAreRecordedWhenTheyChange`); `log.exported` with its range (`audit.TestAnExportIsRecorded`, `cmd/home-mandate.TestAgentAndMandateLifecycle`); the UI names every event, shows an unknown one cleaned and says what each entry of version 1 means (`outcome.test.ts`, `v1.test.ts`); E2E `TestAuditVersion1`, `TestDPoPBoundAgent` and `TestCTMonitoring` against the release image and Home Assistant: a changed time zone of Home Assistant, an export, the binding and rebinding of a DPoP agent, the tokens withdrawn with the stop, the alarm, acknowledgement and state of CT monitoring are recorded, and the log verifies with the reference verifier, anchored; `make e2e-update` from 0.1.x checks the move from version 0 to 1 and that the previous version does not append to the log of the new one
- E2E `TestAuditModeProposalAndLimits` against the release image and Home Assistant: a proposal is told to the approvers, recorded with `mandate.proposed`, expires a day after it was made and does not take effect yet; the proposer's confirmation → `own_proposal` while the other administrator's takes effect; then `list_my_permissions` names no limits and a setpoint outside them is executed without naming them and reaches the demo heat pump; enforced again at once, a new proposal rejected by the other administrator is recorded with `mandate.discarded`/`rejected`, the limits are named again and the log verifies
- Audit log of an earlier format (`request.resource.area`) → archived unchanged and truncated with `log.truncated` and checkpoints, only if its chain is intact; a tampered one is left for start-up to refuse (`audit.TestALegacyLogIsArchivedAndTruncated`, `audit.TestATamperedLegacyLogIsNotArchived`, `audit.TestAnInvalidLogWithoutLegacyEntriesIsNotArchived`)
- Directory not loaded (start, connection lost) => nothing reported as missing, every request denied; at the first start not ready before the first connection's subscriptions are confirmed, also after a refresh that ran earlier (`catalog.TestANewCatalogIsNotReadyBeforeItsFirstConnection`)
- Registry change (entity, device, area or floor registry event), a malformed `state_changed` event, or a state event that changes the category of an entity the directory has => every request `unavailable` until the following snapshot has been taken; a state event that adds an entity or removes one only requests a fetch (the new one is no device before it, the removed one has no state), but a removed entity back with another category counts (`hass.TestAnEntityRemovedOrAddedDuringAFetch`, `catalog.TestARemovedEntityBackWithAnotherCategory`); also while fetching keeps failing; a change during a fetch needs the next one; a rename takes effect with the snapshot, before the new ID can be decided on; a directory older than 30 minutes => not ready; fetches every 10 minutes on their own, failed fetches retried at growing intervals up to 5 s, refused snapshots up to a minute, a request in between served after the current interval, a first fetch when the adapter starts (`hass.TestEventsThatChangeTheDirectory`, `hass.TestRunRetriesWithBackoff`, `hass.TestRetryDelay`, `hass.TestARequestDoesNotCutTheBackoffShort`, `hass.TestRunFetchesAtTheStart`, `catalog.TestNotReadyWhileARegistryChangeIsPending`, `catalog.TestACategoryChangeWaitsForTheSnapshot`, `catalog.TestRenameMovesTheMarkWithTheSnapshot`)
- Snapshot from the adapter that names an ID or identity twice, has invalid areas, no time or more than the limits, an update after a gap or a refusal, more state changes during a fetch than can be kept => refused whole, the last snapshot stays, the catalog is not ready until a snapshot is taken, the log names the reason, never what the adapter sent; a resource with an invalid ID, identity, category, name or area => left out (no device) and logged once; a hostile adapter (`fake.Hostile`) under `-race` never makes the catalog ready on what it must refuse (`catalog.TestRefusedSnapshotsKeepTheLast`, `catalog.TestRejectedResourcesAreLeftOut`, `catalog.TestChangedWithoutABaseAsksForASnapshot`, `catalog.TestTooManyChangesDuringAFetch`, `catalog.TestHostileAdapters`, `catalog.TestReadyConditions`)
- Command to an adapter (#238 step 3a, the contract): an ID, target, identity, category or action that is no identifier within its limits or not in the vocabulary, no deadline, a deadline not after now or more than two minutes ahead (years 0 and 10000 included), more than 16 parameters, a parameter name that is no term, a value of an unknown kind or with a second field set, a number that is not whole, not finite or beyond 2^53-1, a text over the limit or with control or format characters => `ErrInvalidCommand` naming the first invalid parameter by name, the command unchanged (`platform.TestCheckCommand`, `platform.TestCheckCommandReportsTheFirstParamByName`, `platform.TestCheckCommandDoesNotChangeTheCommand`, `platform.FuzzCommand`); an answer with an unknown or empty outcome (also `DONE` or one not UTF-8) => outcome unknown, the claim kept in the detail; a detail with newlines, escapes, format characters, bytes that are not UTF-8 => U+FFFD for each, over 512 bytes => cut on a rune boundary ending with `...`; quotes and `=` stay and give one quoted attribute in slog's text and JSON records (`platform.TestInterpretCleansTheDetail`, `platform.TestInterpretKeepsAnUnknownOutcomeInTheDetail`, `platform.TestADetailIsOneQuotedAttributeInALog`, `fake.TestHostileResultsThroughInterpret`); `platform.Dispatch` with an executor that panics (any value), ends its goroutine, hangs, ignores its context, answers done or refused by the platform after the deadline, writes to the command or keeps the params and writes them after returning (`fake.HostileExecutors`) => outcome unknown (done for the writers) by the deadline, the caller's command unchanged and free of races under `-race`; nothing is called once the context or the deadline ended; an answer not sent or refused by the adapter within 250 ms after the end is taken, any other answer after the end and any answer after the grace is unknown (`platform.TestDispatchTakesANotSentAnswerAtTheEnd`, `platform.TestDispatchWaitsNoLongerThanTheGrace`); an executor that lies `not_sent` is not caught, and the core never resends (`platform.TestDispatch*`, `fake.TestHostileExecutorsThroughDispatch`); the scripted executor sends nothing once its context or the deadline ended, and answers outcome unknown if they end after sending (`fake.TestExecutorSendsNothingOnceCtxOrDeadlineEnded`, `fake.TestExecutorAnswersUnknownWhenCtxEndsAfterSending`)
- Command from the core through the Home Assistant adapter (#238 step 3b): every action of every category in degrees Celsius and Fahrenheit => exactly one service call, the parameters in the vocabulary's names and steps turned back into Home Assistant's (`hass.TestTheExecutorMapsEveryAction`, `mcp.TestTheCoreSendsANeutralCommand`, `mcp.TestATemperatureInFahrenheit`, `mcp.TestCommandParams`, `FuzzCommandEquivalence`); an action off the allowlist, an entity of another domain, one the last fetch does not have or has with another category or identity, a parameter of a wrong kind, name or unit, an arm without a mode => refused by the adapter, nothing sent (`hass.TestTheExecutorRefusesWhatItDoesNotAllow`, `mcp.TestAnotherDeviceUnderTheSameIDIsRefused`, direct and after a confirmation); a command after its deadline => not sent (`hass.TestTheExecutorSendsNothingAfterTheEnd`); each error of the client => the outcome whose audit code and "sent" are those of the core before (`hass.TestTheClientsErrorsBecomeOutcomes`, against a frozen copy); every outcome and every hostile executor through the core => the audit code, `sent` and the idempotency key as before, a panic => `outcome_unknown` with the turn given back (`mcp.TestTheOutcomesOfACommand`, `mcp.TestHostileExecutorsThroughTheCore`, `mcp.TestAPanicGivesTheTurnBack`); a command `CheckCommand` refuses => not sent, logged without values (`mcp.TestAnInvalidCommandIsNotSent`); the deadline is the end of the call timeout or of the grant, whichever comes first, and a call timeout above two minutes is lowered (`mcp.TestTheDeadlineOfACommand`, `mcp.TestTheCallTimeoutStaysWithinTheHorizon`); a key or journal row of the previous version (digest of the service call) => `idempotency_conflict`, nothing sent, and no replay of an old confirmation (`mcp.TestTheFingerprintAtTheUpdate`, E2E `TestUpdateKeepsAgentsMandatesAndLog` with a keyed toggle across the update); the fingerprint is equal exactly when the old digest was (`FuzzFingerprint`)
- Home Assistant data beyond the limits of the directory (a name over 4096 bytes, an area or floor ID that is no area identifier, an area the registry does not list) => names cut, such IDs reshaped stably (printable beginning, `~`, hash) and counted in the log without IDs, every entity keeps its area and floor, the snapshot passes `platform.Check`; an area and a floor that end up with the same ID => the snapshot is refused, nothing dropped (`hass.TestTheSnapshotKeepsTheLimits`, `hass.TestAreaIdentifiers`, `hass.TestClashingAreasRefuseTheSnapshot`, `hass.TestTheSnapshotMapsHomeAssistant`)
- Cover of the class `door`, `garage`, `gate`, without a class (a cover group), of an unknown class or one in another case or with spaces (`Garage`, `BLIND`, ` blind`) => category `gate`, whose `open` is critical, never `cover`; only `awning`, `blind`, `curtain`, `damper`, `shade`, `shutter`, `window` => `cover` (`hass.TestCoversThatMayBeAnEntranceAreGates`). The class comes from the entity registry (`device_class`, else `original_device_class`), never from the state: a state that says `blind` for a registered garage door, or `garage` for a registered blind, changes nothing, a cover without a registry entry is a gate whatever its state says, and a `state_changed` event cannot lower a gate to a cover nor counts as a change (`hass.TestTheRegistryClassDecidesTheCategory`, `hass.TestAStateEventCannotLowerAGateToACover`, `catalog.TestARemovedEntityBackWithAnotherClass`, `hass.FuzzCoverCategory`); a failed, malformed or oversized `get_entries` answer fails the fetch, which is retried (`hass.TestAFailedClassReadFailsTheFetch`, `hass.TestMalformedEntityClassesFail`, `hass.TestOversizedEntityClassesFail`); the covers that are gates without a gate class are logged with their reasons only when that set changes, a cover's change of category between two fetches is logged, with the class free of control characters (`hass.TestCoversCountedAsGatesAreLogged`, `hass.TestACoverCategoryChangeIsLogged`). E2E `TestForgedCoverClassStaysAGate`: a `device_class` of `blind` posted to the state of the demo garage door through `POST /api/states` leaves it a gate
- Critical mark set or removed → only by an administrator with CSRF token; an entity the directory does not know → `not_found`; every change is a `directory.changed` audit entry in the same transaction (a change that cannot be recorded is not made), failed attempts are in the server log
- Template stored, removed, hidden or shown, approver added or removed (UI and command line) → exactly one `template.changed` or `approver.changed` entry in the same transaction, the human as actor (`local-admin` on the command line); unchanged saves, hiding a hidden template, other channels for an approver, refused and unrecordable changes → no entry and no change; `audit verify` and the export include the entries and verify with the specification
- Renames that cannot be stored → held up to 1000, beyond that the catalog is not ready and every request is denied; storing that fails for two minutes → banner; a mark that could not be carried → carried with the next refresh, also after a restart
- Rename of an entity no active mandate names → stored, no audit entry; if it cannot be told which entities mandates name → recorded; more than 50 renames in an hour → notice in the UI and a notification to the approvers, at most once an hour
- Directory changes in the audit log: marks set and removed by a user, carried by the system; renames found by the system, taken over or dismissed by a user, one entry per former ID; an agent as actor, a rename without its former ID or to itself → invalid entry

**Tokens and sign-in**
- No token, wrong scheme, expired, revoked, issued for another resource → 401
- Refresh token used twice → whole chain revoked; within 10 seconds of its first use (grace period) another pair in the same chain instead, but never for another client, another resource, a revoked agent or chain, or during the emergency stop
- PKCE missing or wrong verifier → rejected
- Redirect URI differs (even just in case or by an appended path) → rejected
- Client metadata unreachable, wrong format, client ID ≠ URL → rejected
- Client metadata with another `token_endpoint_auth_method` than `none` → rejected, unless it lists `none` in `token_endpoint_auth_methods_supported` (ChatGPT); a token request with `client_assertion`, `client_assertion_type` or `client_secret` → `invalid_client` (400), with an `Authorization` header → `invalid_client` (401); the code stays usable
- Pairing code wrong, expired, used more than once, brute force → locked after n attempts
- Pairing in the UI: approve or deny with a `pairing_id` that is not the request behind the code (code reissued or request replaced since the check) → `conflict`, nobody admitted; two approvals at once → exactly one wins
- Pairing lock: a locked session or a global lock also refuses a correct code (no oracle); `Retry-After` is the real remaining time; wrong code and unknown request look alike; the code itself is never logged; parallel wrong codes of one session are counted one after the other (no burst past the limit); the global lock is shared by `/pair` and the UI
- Pairing approved shortly before the code expires → the tokens wait at least 2 minutes for the agent's poll, no admitted agent without tokens
- Applying a template that lacks rules, approval or limits → `invalid_mandate`, nothing stored
- Free client identifier shaped like a URL (`https://…`) → refused, so it can never show as a checked domain
- `requested_from` behind a proxy: `X-Forwarded-For` or `Forwarded` from a peer outside the configured trusted proxies → ignored; the address is normalized and at most 45 characters
- MCP request that arrives over loopback under a foreign host name (DNS rebinding) → 403; the host of the public URL, as a proxy on the same host passes it on, and loopback names are served (`mcp.TestHostOnALoopbackListener`, `cmd/home-mandate.TestGatewayBehindAProxy`, issue #161)
- Redirect URIs from client metadata: not `https` (except loopback), with userinfo, fragment, wildcards, control, bidi or format characters, more than 10 or longer than 2048 characters → refused; a later metadata fetch never widens the admitted set
- Admission by a non-admin → rejected
- Client metadata on a private, loopback, link-local, site-local, IPv4-compatible (`::/96`) or Teredo address (also after DNS resolution), other port than 443, redirect, more than 5 KB, repeated keys → rejected without a connection to the private address
- Redirect URI host with characters that could end a CSP directive → rejected
- Sign-in callback without session, with a wrong, reused or expired `state` → rejected; a wrong `state` uses the attempt up
- Session cookie from before the sign-in → worthless afterwards (session fixation)
- Consent without CSRF token, from another origin, or posted twice at the same time → rejected, at most one agent admitted
- Authorization code used twice, expired, for another client, redirect URI or resource → rejected
- Refresh token presented by another OAuth client or for another resource → rejected; a used one from another client revokes nothing (the family stays) and is logged as `auth.rejected`
- Admission during the emergency stop → no agent, no tokens
- Many sign-ins, pairings or metadata fetches from one sender → refused beyond the per-sender limit; all addresses of one IPv6 /64 are one sender, also behind the proxy
- More than 60 requests a minute from one sender or 600 from all to `/oauth/authorize`, the sign-in callback, `/oauth/consent`, `/pair` or `/oauth/device_authorization` (120 and 1200 to `/oauth/token`) → 429 with `Retry-After`, a page for the browser and `temporarily_unavailable` for the agent; the token endpoint counts apart, so a flood of sign-ins does not stop refreshes; metadata and the style sheet are not limited
- Bare `GET /pair`, any number of times → no session; its signed state is bound to the cookie, which a failed attempt clears (a client that keeps the cookie can try again, bounded by the request limits), expires after 10 minutes and is worthless after a restart; the session is created only for an administrator Home Assistant signed in
- Client metadata fetch that failed → not repeated for a minute (at most 100 remembered); not remembered when the caller gave up or all fetch slots were busy, so nobody can block another client's document
- Refused authorization requests, failed sign-ins, refused admissions, reused refresh tokens, requests over the rate limit → logged at most once a minute per kind
- Certificate Transparency (`ctwatch.TestRelayConformanceCT`, the 43 cases of RELAY-v0 section 6.7 in a pinned copy of `ct-v0.json`; `TestParseCertAgreesWithCertSpotter`, `TestPrecertificateAndCertificateAreOne`, `FuzzParseCert`): a wildcard of the parent or one level too deep, a name that merely contains the public name, another home's name → no alarm; a certificate of an earlier key logged at or after its replacement, or with no time of logging → alarm; acknowledgement of another digest, a certificate with the same names or the same key → alarm stays; malformed TBSCertificate, SCT list (lengths, version, time 0 or after 9999, more than 64) → refused; issuer with markup or links → cleaned in every notification; a source's digest that does not fit its certificate → skipped; rate limit → no query before its end; a store failure in any step → nothing told on half-read data; a button pressed by someone not an approver, Home-Mandate's own user or nobody → not acknowledged; an approver without the critical channel in the UI → refused (`ctwatch.TestAcknowledgement*`, `ctwatch.TestStoreFailureAtEachStep`, `ctwatch.TestProxyKeyRefuses`, `api.TestAcknowledgeCertificate`). E2E `TestCTMonitoring`: the release image with stand-ins for both sources finds a foreign certificate and not its own, sends one inventory, rings the bell, and after "This is mine" confirmed by the approver's button the alarm and the bell end. 24 hours without a successful query are a unit test (`ctwatch.TestMonitoringNotPossibleAfter24Hours`), not an E2E scenario.
- DPoP proof (`dpop.TestProofMutations`, `dpop.TestMalformedProofs`, `FuzzParseProof`): `typ` not `dpop+jwt`, `alg` `none`, `HS256`, `RS256` or not fitting the key, `jwk` missing, private (`d`, `k`), off the curve, small-order or non-canonical Ed25519, `crit`, member named twice at any level, signature of another key or changed claims, `htm`/`htu` of another request (host, path, scheme, port; query and fragment ignored), `iat` beyond ±60 s, `jti` missing or longer than 256 bytes, `ath` missing or of another token, two `DPoP` headers, more than 4 KiB → refused; a used `jti` → refused, per key; replay cache full → refused, never an old entry forgotten
- DPoP at the token endpoint (`oauth.TestCodeFlowWithDPoP` and the tests beside it): a proof without a valid nonce → `use_dpop_nonce` with a fresh `DPoP-Nonce`, the code survives; an invalid proof → `invalid_dpop_proof` before the grant is looked at; a bound family refreshed without a proof or with another key → `invalid_dpop_proof`, logged, nothing rotated or revoked; `dpop_jkt` of the code not matched → refused; mode `required` or a client whose metadata say `dpop_bound_access_tokens` without a proof → refused before anybody is admitted; a pairing fetched without a proof where binding is required → its tokens revoked, `dpop_required` logged
- DPoP binding (`agent.TestABoundAgentGetsNoBearerTokens`, `agent.TestABearerAgentBecomesBoundAtRefresh`, `agent.TestAnUnboundFamilyOfABoundAgentCannotBeBoundAtRefresh`): a bound agent gets no Bearer tokens (new family, reconnect, refresh of an older family, DPoP switched off); an older unbound family of a bound agent is withdrawn and cannot be bound to a new key at a refresh, only at a hand-out after a human's approval; a code bound by `dpop_jkt` stays bound when DPoP is switched off; changing `agents.binding` back or `tokens.dpop_jkt` → refused by the database; after the answer to an approval only the token counts, not the proof of the original request (`agent.TestStillAuthorizedChecksOnlyTheToken`)
- DPoP at `/mcp` (`mcp.TestBoundTokensNeedAProofOfTheirKey`): a bound token as Bearer, without a proof, with a proof without `ath`, of another key, URL or method, or replayed → 401 with both challenges; an unbound token with the DPoP scheme → 401; Bearer in mode `required` or with an MCP protocol version that requires DPoP → 401; an expired bound token → 401 with `DPoP error="invalid_token"`, which makes the client refresh

**Approval requests**
- Approver device that is not a notify service of the Companion App (`notify.notify`, a group, a messenger, `mobile_app_` alone) → refused by `approver add`, the API (`approvers` Put) and the Home Assistant client; one stored earlier → not sent, the delivery is logged with the reason
- Answer with an unknown, expired or already used nonce → discarded
- Answer from a non-approver (also without user, or from Home-Mandate's own HA user) → request denied as `invalid_response`, approvers warned (decision W8)
- "Yes" and "No" at the same time → first valid answer counts, second discarded, both logged
- Very long or manipulated "reason" from the agent (control characters, Markdown, links) → truncated, sanitized, marked as the agent's claim
- Invalid action parameters → rejected before a human is asked
- Arming the alarm (`alarm_arm_<mode>`, no service data) → the request shows the mode; an agent that names none is refused (`invalid_params`) before anyone is asked
- A range setpoint (`target_temp_low` with `target_temp_high`) → the request shows both ends with their unit; half a range, or a range with a `temperature`, is refused before anyone is asked; a range on a thermostat without `TARGET_TEMPERATURE_RANGE`, or a single setpoint on one with only that feature → `not_supported`, naming the form the thermostat takes
- Emergency stop, revoked token or changed mandate while the human decides → not executed
- Emergency stop while calls to Home Assistant are under way, however long they take → in force at once, also from the command line; a request that passed every check before it is refused right before the call (direct and confirmed); a slow device holds up no other request (`mcp.TestEmergencyStop…`, E2E `TestEmergencyStopWhileDevicesAreAtWork` with a lock that takes two seconds)
- More than 2 pending approval requests of one agent → refused
- The same agent asks again for the same device after a rejection, an invalid answer or a second timeout in a row → `denied: approval_cooldown` without notifying anyone, logged; the wait doubles from 1 minute to at most 1 hour and ends with an approval or a quiet hour; other devices and agents are not affected; no reachable approver starts no wait
- No approver set up or reachable → denied at once
- Approver without any channel, more than 5 devices, duplicate device, critical actions in the UI without the UI channel → refused when saving
- Admission preview of who may approve (consent page and pairing in the UI): a placeholder or named approver without any channel → marked; nobody reachable for the template's ordinary or critical requests → warned, admission still possible; Home Assistant not answering → unknown, never reachable; Home-Mandate's own user → never counted; names from Home Assistant with markup → shown as text; a hidden or unknown template → `not_found`
- Critical request → never sent to a device without critical requests; a person with only such devices (and no UI for critical actions) counts as unreachable for it
- UI channel for someone who is no administrator → refused when saving (`CheckUI`, called by the API); at the time of a request or answer → no UI channel (also when the check fails)
- Answer in the UI by someone who is no approver of the request (also Home-Mandate's own HA user) → refused, request stays open
- Answer in the UI to a critical action without "critical actions in the UI" → refused, request stays open
- Answer in the UI after the UI channel was switched off, the person removed or the administrator rights withdrawn → refused
- Answer in the UI with an unknown, guessed or truncated request ID, or with the nonce → refused; the request ID is never the nonce
- Phone and UI answer at the same time → exactly one counts; the other gets "already answered"
- Answer on either channel after the timeout, a revocation or the emergency stop → no effect
- Revocation or emergency stop in the gateway while a request is open → ended at once, no further notification sent, the sent ones cleared, recorded as `cancelled` with its `cause` and the matching `denied_by` (only the mandate revoked → `mandate`), never with `by` or `via`
- A request ends in any way (answer on a phone or in the UI, invalid answer, timeout, revocation, emergency stop) → `clear_notification` with its tag on every device it reached, none on a device it did not reach; a failed clearing is logged and changes nothing else
- Notification cleared on Android (`mobile_app_notification_cleared`, issue #49) → sent again once per request and person, after the delay and only if the request is still open, to that person's devices only, same tag and buttons; a second report, a foreign or unknown tag, someone the request did not reach, no user, malformed data, an answer during the delay or a request already ended → nothing sent (`approval.TestClearedNotificationIsSentAgainOncePerPerson`, `approval.TestClearedNotificationIsNotSentAgain`)
- Tap target of a notification → only an https address without user information or a path of Home Assistant's frontend, never the nonce or a request ID; other schemes, `http`, protocol-relative, spaces and over-long targets refused before Home Assistant (`ha.TestNotifyRejects`, `ha.TestNotifyTapTargetAndSticky`, `approval.TestNotificationTapTargetAndSticky`, `cmd/home-mandate.TestTapTarget`)
- The approval journal cannot be written when a request is opened → denied (`failed`, `journal_unavailable`), nobody notified; it cannot be set to `executing` after a confirmation → not executed, recorded as `denied`/`denied_by: audit`/`log_unwritable` with the answer that confirmed it (SPEC-v0 section 9)
- A direct action enters `execution_intents` before Home Assistant is called and leaves it with the entry that records the result, executed or failed (`mcp.TestADirectActionLeavesNoIntentBehind`, `intent.TestIntentEndsWithTheEntry`); the intent cannot be stored → nothing dispatched, `denied`/`audit`/`log_unwritable` with the evaluation, the agent gets `unavailable` (`mcp.TestNothingIsDispatchedWithoutAnIntent`)
- The audit log cannot be written → nothing executed; the denial is kept and written before the next entry once the log is back, oldest first, its intent ended with it; more than 64 kept → the oldest is dropped and logged (`mcp.TestDenialsTheLogCouldNotRecordAreWrittenLater`, `mcp.TestKeptDenialsAreBounded`); a kept denial whose intent cannot be ended in its transaction is written without it, the intent ended on its own, and the denials behind it follow (`mcp.TestAKeptDenialNeverBlocksTheOnesBehindIt`)
- A confirmed action whose journal row cannot be marked `executing` or ended → not executed, `denied`/`audit` with `error: journal_unavailable` and the answer that confirmed it (`mcp.TestNothingHappensWithoutTheJournal`, `mcp.TestAJournalFailureNeverLosesTheEntry`)
- Restart with an intent left → `failed`/`outcome_unknown` with the stored decision, the row deleted in the same transaction, nothing repeated, a second start writes nothing; a corrupt row → minimal entry, an unusable one → deleted and logged (`intent.TestRecoverRecordsEveryIntentOnce`, `intent.TestRecoverWritesAMinimalEntryForACorruptRow`, `cmd/home-mandate.TestExecutionsEndedByARestartAreRecorded`)
- Audit view: an entity ID or action the catalog or the vocabulary does not know is shown as a JSON string shows it, control, format and non-ASCII characters and the backslash escaped, nothing removed (`untrusted.test.ts`, SPEC-v0 section 9.1); a name the catalog knows is Home Assistant's and keeps the cleaning for display text
- Restart with a waiting request → `cancelled`/`interrupted`, never executed or reopened, a tap on its old notification discarded and logged, the notification replaced without buttons; with an execution under way → `failed`/`outcome_unknown` with the recorded answer, never repeated, approvers asked to check the device; a crash during this step and a second start → every entry exactly once; a row whose entry cannot be written → ended, logged, the start goes on
- Ending the journal row inside the audit transaction fails → the entry is written without it and the row ended on its own, both logged; for an execution → not executed, the refusal recorded
- Restart with a row whose stored entry is unreadable or refused by the schema → minimal entry from the row (`approval_interrupted` or `outcome_unknown`); only if that is refused too → ended without an entry, logged
- Database locked by a slow call to Home Assistant → other writers wait (15 s); marking executing gives up after 12 s and nothing is executed
- History with a cause or error outside the known sets => no cause, error `other`; never passed through; the failed codes of a confirmed request, `temperature_unit_changed` included, are passed on (`api.TestHistoryShowsOnlyKnownCausesAndErrors`)
- `perform_action` without an answer within `HM_APPROVAL_WAIT` → a normal result `pending` whose text begins "NOT EXECUTED YET" with the approval ID, nothing executed; the agent's call cut off or cancelled → the request stays open, a later confirmation executes it exactly once, the result in the audit log and the journal
- `approval_status` with another agent's approval ID, an unknown, malformed or expired one → the same `not_found`; `approval_cancel` alike, nothing withdrawn
- `approval_cancel` on an answered or ended request → `conflict`, the answer stands; on an open one → `cancelled`/`withdrawn`, never executed
- A third request of an agent while two are pending, polled or not → `denied: approval_pending`, nobody notified; free again only once one has ended
- More than 120 status and cancel calls of an agent in an hour → `rate_limited`; they leave no audit entry and do not count towards the mandate's requests per hour
- Answer on a phone or in the UI racing with the shutdown → either settled with that answer (executed or denied after it) or discarded and logged like an answer to a closed request, then `interrupted` at the next start; never `cancelled` after it was accepted (`approval.TestNoAnswerIsTakenAfterStopAnswers`, `mcp.TestCloseSettlesAcceptedAnswersAndRefusesLaterOnes`, `mcp.TestAnAnswerRacingWithCloseIsNeverLost`)
- Withdraw and ask again for the same device → `denied: approval_cooldown`, nobody notified; after an end by the emergency stop → asked normally (`mcp.TestAWithdrawalStartsTheWait`)
- Answer within the wait whose execution outlasts the grace → pending with `phase: answered`, text "confirmed by a human … NOT FINISHED YET", never "waiting for a human" (`mcp.TestAnAnsweredCallWaitsOnlyAGrace`)
- Daily token purge → expired access tokens kept for the approval timeout plus 15 minutes, so a late confirmation still finds the token of its request (`cmd/home-mandate.TestTokenPurgeKeepsTokensOfOpenRequests`); results kept in memory forgotten after 15 minutes also without a new request (`mcp.TestOldResultsAreForgottenOnLookup`)
- The same call of an agent for a device while its request is open, also concurrently → no new request, nobody notified, the same approval ID and outcome; one execution (`mcp.TestARepeatedCallAttachesToTheOpenRequest`, `mcp.TestCallRepeatedAfterTheCutOffExecutesOnce`, `mcp.TestConcurrentIdenticalCallsMakeOneRequest`); another action or parameters → `denied: approval_pending` with the open approval ID (`mcp.TestAnotherCallWhileARequestIsOpen`)
- The same call after a confirmed execution within the request's timeout plus 5 minutes, also after a restart → `already_executed`, not executed again; after the window → a new request; `script.run` twice → runs once (`mcp.TestReplayWindow`, `mcp.TestAScriptRunsOnceWithinTheWindow`, `approval.TestReplayFindsTheLastExecutedRequest`)
- Arguments that are not I-JSON (a noncharacter, a lone surrogate, a repeated member name) → `invalid_params` on every tool, no entry (`mcp.TestArgumentsThatAreNotIJSONAreRejected`); a new audit entry with a noncharacter is refused and the request denied, an existing log with one stays valid and can be written on (`audit.TestAppendRefusesNoncharacters`, `audit.TestExistingNoncharacterStaysValid`)
- `idempotency_key`: the same key → attached / the first outcome for 24 hours, beyond the replay window and after a restart; another call → `idempotency_conflict`; malformed → `invalid_params` (`mcp.TestIdempotencyKey`, `approval.TestByIdempotencyKeyAndStateShown`)
- Target state already reached when asking → nobody asked, `failed: already_in_state` (`mcp.TestNobodyIsAskedForWhatIsDoneAlready`); replay window ends when the effect is gone, e.g. locked again by hand (`mcp.TestReplayEndsWhenTheEffectIsGone`); one idempotency key for two devices at once → one request, one conflict (`mcp.TestOneKeyForTwoDevicesAtOnce`); a call attaching while the request is being started gets its expiry and can withdraw it (`mcp.TestAttachingWhileTheRequestStarts`)
- After a reconnect, what fails because Home Assistant's notify service is not up yet (removal, asking again) is tried again on the same connection (`approval.TestRemovalIsRetriedWhileTheNotifyServiceIsNotThereYet`, `approval.TestAskingAgainIsRetriedWhileTheNotifyServiceIsNotThereYet`, `approval.TestRetryDoesNotAskForAnEndedRequest`); a light reported in its target state is still sent (`mcp.TestLightReportedInItsTargetStateIsSent`)
- Agent without `read` on the device => no shortcut (the human is asked), a refusal by the state check is `failed: not_executed`, also from the journal; audit keeps `already_in_state` (`mcp.TestNoStateOracleWithoutRead`); an ended idempotency key => `already_executed` with its time, or the refusal "earlier result of … nothing new was asked" (`mcp.TestAnEndedKeyGivesTheEarlierOutcome`); `turn_on` with data, unknown states, timestamps => no state check (`mcp.TestStateAtExecution`); no fingerprint => `failed`, `call_fingerprint`, nobody asked (`mcp.TestNoRequestWithoutAFingerprint`); the fingerprint counts numbers in whole steps (21.5 degrees as 2150, a volume of 0.4 as 40), a fraction of a step has none, a call of whole numbers keeps its earlier one, and 21.5 degrees is asked and executed (`mcp.TestCallDigestInSteps`, `mcp.TestApprovedFractionalTemperatureIsExecuted`, issue #108); disconnected => no shortcut (`mcp.TestNoShortcutWhileDisconnected`); the device locks of the checks are a fixed set (`mcp.TestStripedLocks`)
- A single timeout → no wait, the agent may ask once more; a second timeout in a row → 1 minute, then doubling; a refusal, an invalid answer or a withdrawal → a wait as before; a timeout after a refusal leaves its wait (`mcp.TestTimeoutsAndInvalidAnswersStartTheWait`, `mcp.TestOnlyConsecutiveTimeoutsWait`)
- `approval_cooldown` and `approval_pending` say when to ask again: text with the time and seconds, structured `retry_after` / `retry_at` in the error result (`mcp.TestTheCooldownSaysWhenToAskAgain`, `mcp.TestApprovalPendingSaysWhenToAskAgain`); every pending answer says to keep calling `approval_status` until it is no longer pending or `open_until` has passed, with `poll_again: true`, a final one without (`mcp.TestStatusSaysWhetherToPollAgain`)
- Every result path's structured content (perform_action executed, pending waiting and answered, already_executed, idempotency, cooldown and approval_pending refusals with retry fields; approval_status pending, executed, journal fallback; approval_cancel; get_state, list_devices, list_my_permissions) validates against the output schema advertised in `tools/list`, read through an MCP client session, and against a strict copy of it, so the schema is open for later fields and still declares every field (`mcp.TestOutputSchemasCoverEveryResult`, `mcp.TestOutputSchemaOfTheAnsweredPhase`)
- `idempotency_key` of a direct action: executed once, the repeat `already_executed` also after a restart, a failure or refusal answered as earlier, another call (also one asked for) `idempotency_conflict`, concurrent calls send once, the key expires after 24 hours, a key cut off by a restart is `failed: outcome_unknown`, one key across approval requests and direct actions (`mcp.TestADirectActionWithAKeyIsExecutedOnce`, `mcp.TestARepeatedKeyGivesTheEarlierFailure`, `mcp.TestAKeyForAnotherDirectCallIsAConflict`, `mcp.TestConcurrentCallsWithTheSameKeySendOnce`, `mcp.TestAKeyExpiresAfter24Hours`, `mcp.TestAKeyOfAnExecutionEndedByARestartIsOutcomeUnknown`, `mcp.TestAKeyIsSharedWithApprovalRequests`); keys deleted with their agent (`removal.TestRemovingAnAgentDeletesItsKeys`) and by the retention (`main.TestRetentionExpiresIdempotencyKeys`); migration 0025 on a database of 0024 (`store.TestDirectKeysMigration`)
- `idempotency_key` of a direct action refused before anything was sent (emergency stop, intent not stored, busy device) => key released, the same key executes once the cause is gone; a call that went out (refused by Home Assistant, answer lost) keeps its outcome; keys never share a lock, a wait for a key ends with the call, no lock is left behind; a key read after the agent gave up is no store fault; a key that cannot be stored => `idempotency_store`; a key gone before its outcome => warning (`mcp.TestAKeyOfACallThatSentNothingIsReleased`, `mcp.TestAKeyOfACallThatWentOutKeepsItsOutcome`, `mcp.TestDifferentKeysNeverWaitForEachOther`, `mcp.TestACallGivenUpWhileWaitingForItsKey`, `mcp.TestARequestGivenUpWhileWaitingForItsKey`, `mcp.TestTheLockOfAKey`, `mcp.TestAKeyReadAfterTheAgentGaveUpIsNoStoreFault`, `mcp.TestAKeyThatCannotBeStoredRefusesTheAction`, `mcp.TestAKeyGoneBeforeItsOutcomeIsAWarning`, `intent.TestAReleasedKeyNamesNothing`, `intent.TestSettleWithoutARunningKeySaysSo`, `intent.TestAClaimThatCannotCountItsRowsIsAStoreError`); a fault of the key table does not stop the intents from being recorded at start (`intent.TestRecoverRecordsTheIntentsWhenTheKeysFail`); a call the agent gave up after its turn and the checks but before it was written => `failed`/`abandoned`, never `ha_unavailable` or `emergency_stop`, key released (once written: `outcome_unknown`, key kept), a request to a human whose key cannot be read => `abandoned` for an agent that gave up, `idempotency_store` for a fault of the key store and `journal_unavailable` for one of the approval journal, also when the store's own bound ended the read while the agent still waited (`mcp.TestACallTheAgentGaveUpBeforeItWasWrittenIsAbandoned`, `mcp.TestAnAbandonedRequestIsNoEmergencyStop`, `mcp.TestARequestWhoseKeyCannotBeReadSaysWhy`)
- The device's turn: a command that gets none within the call timeout (10 s), or a second waiting command of the same agent on the device => `failed: device_busy`, nothing sent, kept while the log cannot be written, also from the journal; a panic during the call gives the turn back; the checks right before the call are bounded; a token check that fails in the store is `unavailable`, no revocation; a confirmation waiting for its turn sees the device removed (`not_found`), marked critical or of another category (`approval_stale`); a direct command waiting for its turn is not sent after its device changed its category; a call refused by Home Assistant while the log cannot be written is recorded later as `ha_error`; a kept entry of a call that went out, dropped beyond the bound, leaves its intent (`mcp.TestTheWaitForATurnIsBounded`, `mcp.TestOneWaitingCommandPerAgentAndDevice`, `mcp.TestABusyDeviceTheLogCannotRecordIsWrittenLater`, `mcp.TestABusyConfirmationFromTheJournal`, `mcp.TestAPanicGivesTheTurnBack`, `mcp.TestTheChecksRightBeforeTheCallAreBounded`, `mcp.TestATokenCheckThatFailsIsNoRevocation`, `mcp.TestAConfirmationWaitingForItsTurnSeesTheDeviceChange`, `mcp.TestADirectCommandWaitingForItsTurnSeesTheCategoryChange`, `mcp.TestARefusedCallTheLogCannotRecordIsWrittenLater`, `mcp.TestADroppedEntryOfACallThatWentOutLeavesItsIntent`)
- Agent without `read` on the device and a stale confirmation => `failed: not_executed`, also from the journal, audit keeps `approval_stale`; a removed device stays `failed: not_found` (`mcp.TestNoDeviceOracleFromAStaleConfirmation`)
- A device that changed while the human decided: marked critical or another category => `denied: approval_stale`, asked again as critical; less critical => executed; removed or renamed => `failed: not_found`, `unavailable` while the directory is not current (`mcp.TestDeviceChangesWhileTheHumanDecides`, `mcp.TestAStaleRequestAskedAgainIsCritical`)
- Repeated calls are `decision` entries without approval, denied by approval (`approval_duplicate`, `already_executed`, `idempotency_conflict`) and count towards the rate limit
- `approval_status` after a restart → from the journal: `denied: approval_interrupted`, `failed: outcome_unknown`; never executed
- Confirmation after the access token that made the request expired (10 minutes) → still executed if nothing revoked token, family or agent (`agent.TestStillAuthorizedIgnoresOnlyTheExpiry`); revoked → not executed
- Journal rows: only devices the request reached (after the delivery); never the nonce or a token; a row never moves back (`ended` → `open`, `executing` → `open`) or enters as `executing`/`ended` (database triggers); ended rows deleted after 24 hours, open ones never
- Approver removed while a request is open → their answer counts as one from anyone else
- Approvers API (`PUT|DELETE api/approvers/{id}`, test): without an admin session or CSRF token → rejected; a device that is not in the registry, more than 5, a duplicate, no channel, `ui_critical` without `ui`, the UI channel for someone who is no administrator now (checked live, fail closed) → `invalid_input` naming only the field; Home-Mandate's own HA user, a system user or someone without a person → refused; the channels of a person are replaced as a whole in one transaction; every change carries the version of the approvers it is based on (`base_version`, missing or malformed → `invalid_input`), the first change wins and one on an older version → `conflict` (409), the UI reloads and says so
- Reach per kind of request and channel (push, UI only, none) matches the channels and the admin role now; candidate devices carry their owner, and the suggestion for critical requests is on only for the person's own iOS devices
- Test notification: only to the approver's stored devices, neutral text without action buttons or nonce, rate limited per approver and overall (`Retry-After`)
- `system.ha.commands` is generated from the allowlist `internal/hass` really uses (a test fails when they differ); `licenses.txt` is served as `text/plain` with `nosniff`
- Bell in Home Assistant (if switched on) → no agent name, device, reason, link, nonce or request ID in it; removed however the request ends

**MCP interface**
- Unknown tool, missing or extra parameters, wrong types → error without internal details
- Entity outside the mandate in `get_state` → identical response as for a non-existent entity
- Oversized requests, deeply nested JSON → rejected
- Attempt to reach administrative functions via MCP → not present
- Read decision `ask`: device not listed in `list_devices`; `ask` or `deny` on an unreadable entity → same answer as for a non-existent one
- Read decision `ask` (issue #46) → a human is asked (action `read`, no state shown or journaled); refused, timed out or nobody to ask → the same refusals as for actions, nothing read; one confirmation covers one read, the next read asks again; a second read while open attaches; the state is read at the confirmation, returned by `get_state` or later by `approval_status`, and gone after 15 minutes (`failed: result_gone`) (`mcp.TestAskReadApprovedReturnsTheState`, `mcp.TestAskReadCoversOneRead`, `mcp.TestAskReadRefused`, `mcp.TestAskReadPendingThenTheState`, `mcp.TestAskReadResultIsNotKept`, `approval.TestReadRequestText`); once reading is denied, the state read is not handed out any more; a read and an action on one device share the open request and the wait after a refusal or withdrawal (`mcp.TestAskReadStateNotHandedOutAfterTheMandateChanged`, `mcp.TestAskReadSharesTheDeviceWithActions`, `mcp.TestAttachedReadGetsTheState`)
- Read decision `deny` with other actions allowed or asked → device in neither `list_devices` nor `list_my_permissions`; every refusal (`deny`, `ask` without asking anyone) and `get_state` → `not_found` like a non-existent device; an allowed action is still executed
- List filters (`area`, `category`, `search`) and cursors that name only unreadable devices → the same empty page and `total` as unknown values; the overview of areas and categories (first page without filters only) leaves out areas with only unreadable devices (`mcp.TestListFilters`, `mcp.TestListCursorOfUnknownDevice`, `mcp.TestListDevicesOverview`)
- List `limit` below 0 or above 500, a cursor that is no entity ID, over-long `search`, `area` or `category` → `invalid_params` before it is counted, as malformed input of the other tools; every valid page counts against the rate limit (`mcp.TestListRejectsBadInput`, `mcp.TestListPagesCountAgainstTheRateLimit`)
- Audit log not writable → nothing executed, nothing read
- Household time zone or Home-Mandate's own Home Assistant user not known (Home Assistant did not answer `get_config` or `auth/current_user`, connection lost) → every tool `unavailable`, `list_devices` and `list_my_permissions` included, no approver asked; both read again at growing intervals until Home Assistant answers, the attempts end with the connection and a stop does not wait for them
- Service parameters outside the declared list, type or range; parameters that widen the target (`entity_id`, `area_id`, …) → rejected before Home Assistant
- Numbers that floating point rounds to a whole step (`50.00000000000000000001` %, `19.990000001` °C), exponents of three digits (`1e400`), text that is no JSON number → `invalid_params`; `2e1` and `20.000` are 20; read from the raw arguments, not the SDK's floating point (`mcp.TestNumbersAreReadExactly`, `mcp.TestParametersAreChecked`)
- HVAC mode not in the Home Assistant profile (`eco`, `Heat`, a number) → `invalid_params`; `heat_cool` evaluated and logged as `auto`, executed as `heat_cool`; a refused mode names the allowed ones in Home Assistant's terms (`mcp.TestClimateModes`, `mcp.TestAgentLearnsItsModes`)
- Editor: no mode checked → reported and not saved, never "every mode" (`MandateEditor` test "limits the modes")
- Attributes carrying access tokens (`entity_picture`, `…token…`, `token=` in values) → never returned
- Agent above its rate limit or without a mandate → refused; refusals logged at most once a minute

**UI**
- Request without CSRF token → rejected
- CSRF token of another user, of a former run, older than two 12-hour periods, twice in the request, or a write with a `Sec-Fetch-Site` other than `same-origin`, or without it and without an `Origin` naming the host asked for → rejected (without `Sec-Fetch-Site` and with the own `Origin`, as over plain HTTP, accepted); the event stream without the token as first message (wrong, extra field, binary, none within 10 s) → closed with 4419, longer than 1 KiB → closed with 1009, from another site (`Sec-Fetch-Site`, or without it an `Origin` other than the host the browser asked for, `X-Forwarded-Host` behind Ingress) or without `Origin` → refused
- Administrator check: no or two `X-Remote-User-Id`, malformed, unknown user, no administrator, deactivated (the owner too) → refused (also for the UI's event stream and unknown paths); Home Assistant not reachable → 503, never an older answer; rights withdrawn → refused within 30 s, an open event stream closed with 4403
- Request limit per user, test notifications per approver and overall, approval answers per person, verification of the audit log → `rate_limited` with the real `Retry-After`; event streams beyond 50 overall, 10 of one user or 5 of one session (direct mode) → `rate_limited`
- Body over 64 KiB, not JSON, unknown or mistyped fields, several objects, a body where none belongs → refused naming at most the field
- Mandate draft with fields beyond the editable ones (`principal`, `default`, `id`) → refused; the identity of a version always comes from the server; a rename without changed rules stores no version but still needs the current version as its base
- Database failure on any endpoint → `internal`, without details, nothing half done (revocation in one transaction)
- The Home Assistant token never in the data directory or the log
- Ingress request from a source other than 172.30.32.2 → rejected; in container mode from any address but `HM_INGRESS_PROXY` (exactly one IP, required with `HM_INGRESS_ADDR`, no range, zone, unspecified or multicast address) → rejected, the Supervisor's address included
- App mode: `supervisor` does not resolve to 172.30.32.2 (or not at all) → the UI stays locked for everyone and an error is logged
- Input containing HTML/script → correctly escaped (Playwright checks the rendering)
- Content Security Policy: Playwright reports every CSP violation as a test failure
- Build contains no references to external hosts (check of the `dist/` directory)
- API call without a valid Ingress session or as a non-admin → rejected
- Mandate editor: critical actions without approval → only through the separate confirmation; any edit of the rule's scope, actions or conditions takes the confirmation back
- Edit put on top of a newer version (conflict): a confirmation for critical actions that the newer version took back → dropped, never sent as confirmed
- Save of an edit based on an outdated version → conflict shown, nothing overwritten; an undo of a deleted rule never reaches into a version taken over from the server
- Save summary and version compare: a rule that allows critical actions without approval → never shown as a plain "allowed"; critical changes are never cut from a long list
- Device list not loadable → the save summary says the effect is unknown, never "no effect"
- Draft that would not apply right now (not yet valid, expired, revoked) → the preview says so; a longer validity is flagged in the save summary
- Device, area and agent names with HTML, bidi overrides or control characters in the editor, preview and versions → shown as text, isolated
- Approval request with service data (`set_temperature`, `set_cover_position`, `brightness_pct`, …) → the UI card and its approve confirmation show every field, cleaned like the push text (each name and value at most 80 characters, isolated); the confirmation also carries the critical marker
- Write answered with `csrf_invalid` (token rotated while the page stays open) → the UI fetches a fresh session and repeats the write once; the emergency stop, a revoke and an approval answer work without a page reload; a second refusal is reported
- Agent whose client ID equals a page name (`pair`, `browser`) → its page, revoke dialog and audit filter stay reachable (agent pages live under `#/agents/id/…`)
- URL query with keys named `__proto__`, `constructor`, `toString` or `hasOwnProperty` → treated as plain unknown keys, the page loads
- Live announcement of a new approval request → the agent's name is followed by the "unverified" marker, as everywhere it is shown
- Answer to an approval request in the UI that gets no clear answer from the server (network down, timeout, 5xx from the server or a proxy) → the UI never claims it failed; it says the outcome is unclear and the history shows it; the buttons stay busy until the list shows the outcome
- One agent with the worst-case name (bidi override and isolate, markup, line breaks and tabs, zero-width and blank-looking letters, stacked combining marks, one long word, over 500 characters) and a request reason of the same kind, on every screen that shows agent text (overview, requests and the approval confirmation, audit log and entry, agents, agent page, revoke dialog, mandates, editor, pairing candidate) → no bidi, zero-width or line-break characters reach the page, at most 500 characters, at most two stacked marks, no element or `javascript:` link from it, no overflow at 375 and 1280 px in ltr and rtl (`web/e2e/hostile.spec.ts`; it fails when the cleaning is switched off)
- Agent and display names made only of blank-looking letters (Hangul fillers, braille blank), variation selectors or stacked combining marks → cleaned; a display name without a letter or digit → refused (UI and server alike)
- MCP address with quotes, spaces, `;`, `$`, backticks, a backslash or a line break, or not built from the configuration → no copy-paste command is shown; the server never derives it from request headers
- Revoke whose answer is lost although the server revoked → the UI reloads and shows the agent as revoked; a repeated revoke answers like the first; agent, tokens, mandate and pending approvals end in one transaction
- `apply-template`, `POST mandates` and pairing approval with a template whose rules allow critical actions without approval → refused without the separate confirmation, like a mandate edit; the UI then asks for it in a box that names the template, the agent and every such rule, with Cancel first and focused (Escape cancels, another template drops it), and only "Allow without approval" repeats the request with the confirmation
- Mandate change from an agent's page based on an outdated version → `conflict`, nothing replaced
- Removing an active mandate or agent (UI, API, command line) → `conflict` / refused, nothing removed; a database trigger refuses a removed one that is not revoked; removing a removed one records nothing
- Older version, a version without `version`, a later version or the same ID for another agent offered after the mandate was removed and its data deleted → refused (tombstone keeps `highest_version`; `mandate.TestARemovedMandateIsNeverAcceptedAgain`)
- Revoke and remove in one step → `agent.revoked`, `mandate.revoked`, then the removals; a removal that fails rolls the revocation back
- Retention: a revoked agent or mandate is removed by the system only once no audit entry refers to it; its data is deleted only after its removal entry left the log too; one a human removed is not recorded again (`removal.TestExpire`)

**Audit log**
- Tampered entry in the database → chain verification fails and reports the position
- Log rewritten consistently by someone who can write the database → `audit verify` reports it anchored only up to the last checkpoint; a checkpoint signed with another key or for another log ID → invalid
- Shortening of the log with an agent as actor → refused; every shortening is followed by a checkpoint
- Checkpoint key: created only by `serve` (atomically, mode 0600, no temporary file left), never by `audit verify` or `audit key`; a symbolic link, a directory or a key file with group or world access → refused; key missing while the log has checkpoints → `serve` and the command line refuse with a clear message, no new key
- Retention with the clock years ahead → only entries older than 30 days before the newest entry of activity are deleted, never the whole log; at most a tenth of the entries per run; clock behind the newest entry → nothing deleted, a warning, the next run tries again
- Beginning of the log deleted with a forged `log.truncated` entry (needs no key) → `audit verify` prints `first_seq` and `truncation=unanchored` and fails, the UI shows the chain broken at the first remaining entry, the gateway starts but logs an error; if the log has checkpoints but none covers the `log.truncated` entry (`truncation=tampered`) → treated as a broken chain, the gateway does not start
- No tokens, nonces or HA credentials in logs (a test searches the log output of all E2E runs)
- Audit view of a removed mandate → still named (from the tombstone), version number resolved while its versions are kept
- Search text with `%`, `_`, `\`, quotes, control, bidi or zero-width characters → cleaned, then matched literally (bound parameter, wildcards escaped or `instr`); errors name only `/q`, never the text
- Search text over 100 characters after cleaning, a repeated `q`, or invalid UTF-8 → `invalid_input`, nothing run; empty or whitespace-only `q` → same result as no search
- Search: client and server clean and fold case the same way (shared test vectors incl. ß, İ, Σ/ς, composed/decomposed é); device and area names are matched as the UI shows them
- Search over a large log or catalog (one-letter `q`, 40,000 devices) → finishes within the query timeout, no SQL variable limit hit, writing the log is not blocked
- Search text and the query string never appear in logs
- Agent named like a device or area → the search finds only that agent's own entries, shown as the agent's claim
- Link with a crafted `agent` or `device` filter (hidden characters, look-alike letters, not an HA ID) → filter ignored, never shown as a clean-looking value that filters something else
- Audit log or search requested without an admin session or over MCP → rejected or not present

**Home Assistant connection**
- WebSocket command not on the allowlist (ARCHITECTURE section 11.2) → rejected before sending, nothing reaches HA
- `subscribe_events` for an event type not on the allowlist → rejected before sending
- A subscription HA refuses after a reconnect, or does not confirm within 10 s while it answers pings => a required one ends the connection without `OnConnect` and it is made again, an optional one is logged and skipped (`ha.TestOnConnectSkipsAConnectionWithARefusedSubscription`, `ha.TestOnConnectRunsWhenOnlyOptionalSubscriptionsAreRefused`, `ha.TestAnUnansweredRequiredSubscriptionEndsTheConnection`, `ha.TestAnUnansweredOptionalSubscriptionIsSkipped`)
- A service call that cannot be encoded (NaN in the data) => never sent, `ha.ErrNotEncodable`, recorded `ha_error` as not sent, its idempotency key released like one refused by the allowlist (`ha.TestCallServiceThatCannotBeEncodedIsNotSent`, `mcp.TestAKeyOfACallTheClientRefusedIsReleased`)
- `auth_invalid` → no retry, permanent error state
- Connection lost with requests in flight → they fail immediately, nothing is executed after reconnecting
- Oversized or malformed message from HA → connection closed, no panic
- Plaintext `ws://`/`http://` beyond the hosts of the mode (app mode: `supervisor` and `homeassistant` resolving into `172.30.32.0/23`; container mode: loopback only, `supervisor` refused), also after DNS resolution (e.g. `homeassistant` → an address outside the hassio network) → refused; redirects are not followed; untrusted TLS certificate → refused
- Access token in logs, error messages or formatted configuration → never (redacted)
- `HM_HA_TOKEN_FILE` not a regular file, or readable by group or others → start refused; `HM_HA_TOKEN` → removed from the environment once read (injected function in tests)

**Storage**
- Checksum of an applied migration changed → start aborted
- Database schema newer than the binary → start aborted (no downgrade)
- Database directory writable by group or others, or not owned by the service user; database file readable by others, a symlink or hard link → start aborted; the error names the fix (`chmod`, or `chown -R UID:GID` of the data directory for one of another user, as after an upgrade from a container that ran as root; E2E: the release image as UID 65532 on the test's data directory)
- Token, certificate or key file the service user may not read → start aborted with its UID and the `chown` to run

**Test interface (SPEC-v0 section 10.1)**
- The release binary depends on `tools/conformance` or the harness of the specification → a test fails (`go list -deps ./cmd/home-mandate`)
- A tag in the wrong place: an alpha off `main`, a release candidate or a version off its release branch, a version without a release candidate that passed its gate on the same commit, a release behind a version that is out, or no version at all → `release.yml` refuses before anything is built (`home-mandate/.github/actions/release-verify`; its tests, a table of tags, branches and what GitHub answers, are kept with it)
- A vulnerability on the newest release branch → the nightly check (`scheduled.yml`) opens an issue, as for `main`
- HTTP binding without or with a wrong bearer token → 401; a token shorter than 32 characters or an address other than loopback → refused at start

**Mandate templates**
- Storing, changing, removing or hiding with a name starting with `hm-` that is no base template → refused; changing or removing a base template → refused (`builtin_template`), saving it under a new name works
- Hidden base template → not offered at admission or for a new mandate, and refused when named anyway
- `$approvers` → replaced at admission by the admitting human plus every approver, without duplicates; nobody to put there (command line without approvers) → admission refused; any value starting with `$` in a mandate (also at rule level) → storing refused
- Changing a template without the digest of the version it started from, or with an outdated one → `conflict`, nothing overwritten
- Template allowing critical actions without approval → stored only with the separate confirmation, as for mandates
- Plain-words summary of a template on the consent page and in the UI: every allowed, asked and denied category is named, the default (`deny`) is said; names and descriptions are escaped
- Template changed between showing it and approving it (consent page or the UI's pairing) → nobody admitted (`conflict`); a choice without the digest of what was shown → refused
- Two edits of the same template version at once (also from another process such as the command line) → exactly one is stored, the other is a conflict
- Template granting critical actions without approval → not offered on the consent page (which asks for no separate confirmation); admitted only through the UI with it
- Device IDs, areas and names in a template's summary containing markup → shown as text

**Sign-in, consent and pairing pages**
- In a real browser (`web/e2e-live/oauth.spec.ts`): approving sends the code to the agent's loopback redirect, which the consent page's `form-action` allows, and only the PKCE verifier redeems it, once; denying sends `access_denied` without a code; someone who is no administrator is refused after Home Assistant's sign-in and the agent hears nothing; a hidden base template is not offered; exactly the approved agents are admitted, by the human who approved them
- Referrer policy `no-referrer` on these pages → a browser sends `Origin: null` with the consent and pairing forms, which the same-origin check refuses: the pages keep `same-origin` (header and meta), which sends the real origin to themselves and no referrer to other origins; a form post with `Origin: null`, another origin or without `Origin` stays refused (`oauth.TestConsentRejects`, `oauth.TestConsentNeedsTheOrigin`, `oauth.TestPairRejects`); under an https public origin only the `__Host-` session cookie counts (`oauth.TestOnlyTheHostPrefixedCookieCounts`)

**UI in direct mode (container mode without Ingress)**
- No certificate or no `https://` public URL → no UI, `/ui/` answers 404
- Request without session cookie, with an unknown, guessed, expired (12 hours) or idle (30 minutes) session, or after a restart → API `unauthenticated`, page sends to the sign-in
- Sign-in callback without the sign-in cookie, with another `state`, a reused or malformed code, or a code Home Assistant refuses → refused, no session; the Home Assistant tokens of a sign-in are revoked in every case
- Signed-in user who is no administrator, or not active → no session; administrator rights withdrawn later → refused within 30 s, an open event stream closed with 4403
- Session ID unchanged by the sign-in (fixation) → impossible: every sign-in issues a new ID and the sign-in cookie is cleared
- Cookie without `__Host-` prefix, `Secure`, `HttpOnly`, `SameSite=Strict` or with a domain → test fails
- Sign-out without CSRF token or from another site → refused; after sign-out the old cookie is worthless
- Sixth session of a user → the oldest ends; all sessions taken → the sign-in says "busy"
- Sign-in starts and callbacks beyond 10 a minute from one sender (IPv6 by /64) or 60 a minute overall → the sign-in says "busy", Home Assistant is not asked, a refused callback leaves its sign-in usable; a fifth sign-in while four wait for Home Assistant → "busy" without asking it
- Flood of sign-in starts from many senders → within a minute it cannot push out a sign-in in progress, which ends once the minute is over; a flood over several minutes makes the oldest sign-in in progress give way (of the address first), never a refusal for good; the table stays bounded and nothing else grows with unauthenticated requests
- Every answer in direct mode → `Strict-Transport-Security: max-age=31536000` (no `includeSubDomains`) and `Cross-Origin-Opener-Policy: same-origin`; behind Ingress → neither
- `X-Remote-User-Id` or `X-Forwarded-Host` sent by the client in direct mode → ignored, never a user or an origin; an agent's bearer token on `/ui/api` → no user
- Path tricks on the prefix (`/ui/../api`, `/ui/api%2f…`, `/ui//api`, encoded dots) → never a session without signing in
- Inactive Home Assistant user → no session
- Event stream with an `Origin` other than the public URL, or none → refused
- Page framed by another page → refused by CSP (`frame-ancestors 'none'`)

**Transport**
- TLS 1.2 or older → connection rejected
- Handshake with `X25519MLKEM768` is negotiated when the client offers it
- Plaintext HTTP to the TLS port → no answer in plaintext
- Certificate that does not cover the host of the public URL → start aborted; as a renewal → not taken over, the previous one stays and the error is logged and shown
- Renewed certificate and key → the next handshake uses them, without a restart, also when size and modification time stayed the same (compared by content); a key that does not belong to the certificate, a half-written, unreadable or oversized file, or a renewal not valid now (expired, not yet valid) → previous pair stays, retried at the next look (at most once a minute); the UI's status looks at the files too, without a handshake
- Certificate valid for less than 14 days → warning in the log and in the UI

**Behind a reverse proxy (`HM_PROXY`)**
- `HM_PROXY` as a range, a list, a host name, with a zone, unspecified or multicast → start refused; without an https `HM_PUBLIC_URL` → start refused; without `HM_PROXY` plaintext beyond loopback stays refused
- `HM_PROXY` in app mode → start refused (not available there yet)
- Request from any address but the proxy (also one whose `X-Forwarded-For` names the proxy) → empty 403, on every path; logged at most once a minute
- Sender: the last entry of the last `X-Forwarded-For` line; client-written earlier entries ignored; missing, empty, with a port or no address → the proxy itself
- Without a certificate of its own: UI in direct mode, sign-in redirect and OAuth issuer from the public URL, MCP address shown in the UI; the UI says TLS ends at the proxy instead of warning about a missing certificate

## 5. Checking internationalization

Every commit automatically checks:
- **Completeness:** every key exists in `de` and `en`; no orphaned keys.
- **Placeholders:** same variables in all languages; every message is valid ICU MessageFormat,
  every plural or select has an `other` case, and numbers are written `{count, number}` (never
  `#`, which would not be formatted for the locale).
- **Usage:** every catalog key is used in the sources. Keys of screens not built yet are listed
  in `web/scripts/i18n-pending.json`; a listed key that is used, or that left the catalog, fails
  the check. The list must be empty for the release.
- **No hard-coded texts:** lint rule against visible strings in Svelte components outside the
  message catalogs.
- **Pseudo-localization:** a test build (`pnpm build:pseudo`) with texts lengthened by 40 % and
  accented characters; the padding comes in word-sized pieces (at most 8 characters), so it
  lengthens texts the way a real language does instead of adding one unbreakable word.
  Playwright checks every screen for truncation and overflow (screen sweep, section 3). The
  release build does not contain it.
- **Formatting:** unit tests for date, time, numbers and relative times in `de-DE` and
  `en-US`, each with a household time zone that differs from the test machine's time zone;
  edge case DST change on 2026-10-25.
- **Server texts:** approval notifications are rendered in both languages and compared against
  stored references.

## 6. Rules

- A bug is first reproduced as a failing test, then fixed.
- Tests check behaviour, not implementation details. No tests that only test mocks.
- No skipped tests on the main branch. Flaky tests are fixed, not disabled.
- Test data contains no real credentials; secrets are generated per run.

## 7. Obligations of the PEP (SPEC-v0 section 11)

How Home-Mandate meets each obligation and which tests show it. Gaps are listed, not hidden.

### 11.1 Approval

| Item | How | Tests | Gap |
|---|---|---|---|
| 1 Who | A push answer counts only from a `context.user_id` among the approvers of the request (critical requests, including those on devices the household marked, only on devices where critical requests are on); anyone else denies as `invalid_response` and warns the approvers; the UI checks approver and administrator now; nobody reachable → `denied: no_approver` | `approval.TestAnswerFromANonApprover`, `approval.TestAnswerWithoutUserIsInvalid`, `approval.TestNoApproverCanBeReached`, `approval.TestUIAnswerRejectsUnknownRequestsAndUsers`, `approval.TestWithdrawnApprover`, `api.TestAnswerRefusals`, `mcp.TestRefusedApprovals` | |
| 2 What is confirmed | The nonce belongs to one pending request (agent, entity, action, parameters); after the answer the digest of a new evaluation must equal the confirmed one; the push and the UI show the agent's name with its `client_id`, the device with its entity ID, and the reason marked as the agent's claim | `approval.TestParametersAreShown`, `approval.TestShownParamsAndText`, `approval.TestSanitize`, `mcp.TestApprovalShowsTheServiceData`, `mcp.TestRequestIsMarkedAndChannelRecorded`, `api.TestOpenApprovals`, `approval.TestPushNamesAgentAndDeviceByID` | |
| 3 Once | 128-bit nonce from `crypto/rand`, stored as a hash, first answer wins | `approval.TestFirstAnswerCounts`, `approval.TestForeignAndMalformedAnswersAreIgnored`, `approval.TestSecondAnswerAfterTheEnd`, `approval.TestPhoneAndUIRace`, `approval.TestThreeWayRace` | |
| 4 Independent of the agent | MCP has six tools, none answers (`approval_status` only reads, `approval_cancel` only withdraws); answers come only from Home Assistant notification events or the administrator UI behind Ingress | `mcp.TestOnlyTheSixToolsExist`, `mcp.TestApprovalCancel`, `api.TestOnlyTheSupervisorIsServed`, `api.TestAPINeedsAnAdministrator` | |
| 5 In time | The wait ends at the shorter of the rule's timeout and `HM_APPROVAL_TIMEOUT`; rejection and invalid answers deny; right before the call the confirmation must be younger than that timeout, and the call ends at that point at the latest ; the request is decoupled from the agent's call: the call waits at most `HM_APPROVAL_WAIT` and returns a pending result, an abandoned call ends nothing, a confirmation is executed when it arrives (in the background, once), never when the agent fetches the result | `mcp.TestPendingResultThenTheOutcome`, `mcp.TestAnAbandonedCallLeavesTheRequestOpen`, `mcp.TestPendingWithTheApprovalService`, `approval.TestTheRequestOutlivesTheCall`, `approval.TestTimeout`, `approval.TestMandateTimeoutShortensTheWait`, `approval.TestDefaultUpperLimit`, `mcp.TestExpiredConfirmationIsNotExecuted`, `mcp.TestApprovalValidity`, `mcp.TestRefusedApprovals` | |
| 6 Evaluated again | After the answer: emergency stop, token and a fresh evaluation; executed only if not `deny` and the digest is unchanged | `mcp.TestChecksAfterApproval`, `mcp.TestRevokedTokenAfterApproval`, `mcp.TestMandateUnavailableAfterApproval` | Expiry and a closing time window after the answer are covered by the fresh evaluation, without tests of their own |
| 7 Limited | At most 2 waiting requests per agent, counted until they end (not until the call returns), further ones `denied: approval_pending`; the rate limit runs before the decision, so `ask` counts; after a request that was not approved, asking again for the device waits (`denied: approval_cooldown`) | `mcp.TestPendingAsksAreBounded`, `mcp.TestPendingRequestsCountUntilTheyEnd`, `mcp.TestRateLimit`, `mcp.TestAskRequestsCountTowardsTheRateLimit`, `mcp.TestAskingAgainAfterARefusalWaits` | |
| 8 Ended without an answer | Revocation, emergency stop and the agent's withdrawal (`approval_cancel`, `cause: withdrawn`, `denied_by: approval`, never for an answered request) end waiting requests as `cancelled` with `cause` (`revoked` → `denied_by: authentication` if the agent's token no longer counts, else `mandate`; `emergency_stop` → `emergency_stop`), without `by` or `via`; the notifications are cleared by their tag on every device the request reached, however it ends | `approval.TestCancel`, `approval.TestCancelRequest`, `mcp.TestApprovalCancel`, `mcp.TestStatusAfterEmergencyStopAndRevocation`, `approval.TestSecondAnswerAfterTheEnd`, `approval.TestNotificationsAreClearedHoweverTheRequestEnds`, `mcp.TestCancelledApprovals`, `audit.TestCancelledApprovalsWithTheirCause`, `ha.TestNotifyWithTagAndClear` | Clearing depends on the Companion App (iOS 2021.5 or later, app recently used) |
| 9 Not across a restart | Every request is in `approval_journal` before the first notification (else denied, nobody notified); `executing` is committed before Home Assistant is called; every end commits with its audit entry. At start, before the gateway exists, `open` → `cancelled`/`interrupted`, `executing` → `failed`/`outcome_unknown` with the recorded answer, each entry together with the end of its row (no duplicate after a crash); once Home Assistant is connected the notifications are replaced without buttons under the same tag; nonces never stored | `approval.TestRequestIsJournaledBeforeAnyoneIsNotified`, `approval.TestRequestIsDeniedWithoutTheJournal`, `approval.TestRecoverEndsWhatTheLastProcessLeft`, `approval.TestRecoverIsIdempotentAfterACrash`, `approval.TestAnnounceReplacesTheNotificationsOnce`, `approval.TestAnnounceKeepsANoticeThatReachedNobody`, `approval.TestRecoverWritesAMinimalEntryForACorruptRow`, `approval.TestJournalListsOnlyTheDevicesReached`, `approval.TestDrainWaitsForRemovalsBounded`, `mcp.TestAJournalFailureNeverLosesTheEntry`, `mcp.TestExecutingIsBounded`, `store.TestBusyTimeoutCoversTheCallToHomeAssistant`, `mcp.TestConfirmedRequestIsExecutingDuringTheCall`, `mcp.TestEveryEndEndsTheJournalEntry`, `mcp.TestNothingHappensWithoutTheJournal`, `cmd/home-mandate.TestRequestsEndedByARestartAreRecordedAndAnnounced`, `store.TestApprovalJournalOnlyMovesForward`, `mcp.TestStatusAfterARestart`, `mcp.TestAnAnswerRacingWithCloseIsNeverLost`; direct actions (SPEC-v0 section 9): `mcp.TestADirectActionLeavesNoIntentBehind`, `mcp.TestNothingIsDispatchedWithoutAnIntent`, `mcp.TestDenialsTheLogCouldNotRecordAreWrittenLater`, `mcp.TestAKeptDenialNeverBlocksTheOnesBehindIt`, `mcp.TestKeptDenialsAreBounded`, `intent.TestRecoverRecordsEveryIntentOnce`, `cmd/home-mandate.TestExecutionsEndedByARestartAreRecorded` | Killing the process in each phase: E2E `TestRestartWhileARequestIsOpen`, `TestRestartWhileAConfirmedRequestIsExecuting`, `TestRestartAfterAnExecutionTheAgentHasNotFetched`; a full disk is not an E2E scenario yet |
| 10 The state that was shown | The state when asked is recorded and shown (push and UI); after the confirmation the target state already reached → `failed`/`already_in_state`, another state → `failed`/`state_changed`; a light is sent even in its target state; table of target states in ARCHITECTURE section 7; stateless actions and unknown states have no check | `mcp.TestStateAtExecution`, `mcp.TestTwoAgentsOpenTheGarageOnce`, `approval.TestNotificationShowsTheState`, `api.TestOpenApprovals` | Value setters without a reliable attribute (light `set`) have no check |
| 11 What the resource can do | A lock without `OPEN`, a cover without `STOP`, an on/off light's brightness, a climate mode it lacks, …: nobody asked, `failed`/`not_supported` without `approval`, the agent learns what it can do (only if it may read the device, else the bare code); permissions list only what each device can do, the UI's device catalog keeps the whole vocabulary; nothing reported → asked as before | `mcp.TestCanDo`, `mcp.TestActionsItCanDo`, `mcp.TestNobodyIsAskedForWhatTheDeviceCannotDo`, `mcp.TestWhatTheDeviceCanDoOnlyForAgentsThatMayReadIt`, `mcp.TestPermissionsListOnlyWhatTheDeviceCanDo`, `api.TestDevices` | Features an integration does not report are not known |
| Audit | Every outcome with `approval.outcome`, `by`, `via`; a cancelled request with its `cause` | `mcp.TestCancelledApprovals`, `mcp.TestApprovalEntriesNameTheirRequest`, `audit.TestApprovedAskIsRecordedWithApproval`, `audit.TestApprovalChannelAndCancellation`, `audit.TestCancelledApprovalsWithTheirCause`, `api.TestApprovalHistory` | |

### 11.2 Rate limit

| Item | How | Tests | Gap |
|---|---|---|---|
| N in every 3600 s | `home-mandate/spec/ratelimit` keeps the timestamps of the last hour | `mcp.TestRateLimit`; in the specification `TestNoBurstAfterAnIdlePeriod`, `TestWindowBoundaryIsExact` | |
| Counted per mandate | Key `mandate:<id>`; without a mandate the agent is counted on its own; restored per mandate | `pdp.TestRateLimitOfTheCandidates`, `pdp.TestRateKeyIsTheMandate`, `audit.TestRequestsSince` | |
| Every request counts | The limiter runs before every decision and before lists | `mcp.TestRateLimit`, `mcp.TestAgentsWithoutMandateAreRateLimited` | |
| Refusals by the limit or the stop do not count | The stop is checked first; the limiter does not count its own refusals | `mcp.TestEmergencyStopIsEnforcedByThePEP`; in the specification `TestDeniedRequestsDoNotCount` | |
| Survives a restart | Restored from the decisions of the last hour in the audit log, up to the highest limit a mandate can set (1000) for each key | `cmd/home-mandate.TestRestoredLimiterCountsTheLastHour`, `cmd/home-mandate.TestRestoredLimiterKeepsTheHighestLimit`, `audit.TestRequestsSince` | Lists leave no audit entry and are not restored |
| Change of N | Read from the candidates for every request | `pdp.TestRateLimitOfTheCandidates`; in the specification `TestLoweredLimitAppliesAtOnce` | |
| Compaction | At most one rate-limit entry per agent and interval | `mcp.TestRateLimitRefusalsAreLoggedOncePerInterval` | |

### 11.3 Revocation and emergency stop

| Item | How | Tests |
|---|---|---|
| Next evaluation, no caching | Candidates are read for every request; revoked mandates and agents are no candidates | `mandate.TestCandidatesAreTheActiveMandatesOfAnActiveAgent`, `pdp.TestSelectionCasesOverHTTP`, `mcp.TestAuthentication` |
| Waiting approvals end | Revoking a mandate or an agent cancels its requests (`cancelled`, `cause: revoked`, `denied_by` `authentication` or `mandate`); the emergency stop all of them (`cause: emergency_stop`) | `api.TestRevokeMandate`, `api.TestRevokeAgent`, `approval.TestCancel`, `mcp.TestCancelledApprovals` |
| Emergency stop | Checked before everything, `denied_by: emergency_stop`, ends waiting requests, recorded, released only by a human (UI or CLI) | `mcp.TestEmergencyStopIsEnforcedByThePEP`, `mcp.TestEmergencyStopRefusesLists`, `api.TestEmergencyStop`, `cmd/home-mandate.TestEmergencyStopCommand` |
| Removal | Only revoked mandates and agents; revocations recorded first in one step; no audit entry deleted; data deleted only once no entry refers to it; highest version kept | `agent.TestOnlyARevokedAgentIsRemoved`, `mandate.TestOnlyARevokedMandateIsRemoved`, `mandate.TestARemovedMandateIsNeverAcceptedAgain`, `removal.TestRevokeAndRemoveInOneStep`, `removal.TestExpire`, `api.TestRemoveAgent`, `cmd/home-mandate.TestRemoveCommands` |
| Emergency stop | Every tool denied with `emergency_stop` while the token stays valid and rotates; after the release the agent carries on; with revoked tokens the release brings none back; nothing is admitted during the stop; a state read before it is not handed out | `agent.TestEmergencyStop`, `agent.TestWithdrawAllTokens`, `mcp.TestEmergencyStopDeniesEveryToolWithTheTokenStillValid`, `mcp.TestAskReadStateNotHandedOutDuringTheEmergencyStop`, `api.TestEmergencyStop`, scenario 7 | |
| Reconnection | Only a human, only active agents of the same OAuth client without a valid token, withdrawn tokens stay invalid, recorded with the human as actor | `agent.TestReconnectIssuesNewTokensToTheExistingAgent`, `agent.TestReconnectNeedsAHuman`, `oauth.TestConsentOffersToReconnectAfterAnEmergencyStop`, `oauth.TestReconnectRaceIsRefused`, `oauth.TestReconnectInTheUI`, `api.TestReconnectInThePairing` |

### 11.4 Clock and directory

| Item | How | Tests | Gap |
|---|---|---|---|
| Clock | Nothing is decided while the clock lies more than a minute behind the latest time in the audit log (`clock_behind`); a failed check counts as behind; `audit accept-clock` after a clock that ran ahead | `audit.TestClockBehindTheNewestEntry`, `mcp.TestNothingIsDecidedWhileTheClockIsBehind`, `api.TestSystem` | |
| Directory | Exact lookup; unknown => `unknown_resource`; a rename keeps the rules on the former ID in force until a human resolves it, marks carried; set of areas with the floor; devices that leave or enter an area a rule names are reported | `pdp.TestUnknownEntityIsDenied`, `pdp.TestRulesOnAFormerIDKeepApplying`, `catalog.TestRenamesAreFoundByIdentity`, `catalog.TestRenamesWhileAwayTakeEffect`, `catalog.TestRegistryIDsFindRenamesAfterAnOutage`, `api.TestRenamesAreListedAppliedAndDismissed`, `catalog.TestAreasIncludeTheFloorOfTheArea`, `api.TestAreaMovesAreListedAndDismissed` | |

