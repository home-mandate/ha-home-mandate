// SPDX-License-Identifier: AGPL-3.0-or-later

// Contract of the JSON API between the UI and the gateway (internal/api), version 2. The
// Go side implements exactly these shapes; field names are snake_case as on the wire. All
// times are RFC 3339 strings in UTC and are formatted for display in the household time
// zone (src/lib/format.ts). Paths are relative ("api/…") because Ingress serves the UI
// under a per-installation prefix. Live changes arrive over the WebSocket api/events
// (ServerEvent at the end); after every (re)connect the UI reloads what it shows.

/** UI languages at release. */
export type Language = 'de' | 'en';

// HTTP status per error code (see ApiErrorCode at the end):
// 400 invalid_input, pairing_code_invalid · 401 unauthenticated · 403 forbidden,
// csrf_invalid, own_proposal · 404 not_found · 409 conflict, builtin_template · 410 pairing_code_expired ·
// 413 too_large · 422 invalid_mandate, critical_confirmation_required, no_approvers ·
// 429 rate_limited, pairing_locked ·
// 500 internal · 503 unavailable (Home Assistant not reachable).

// ---------------------------------------------------------------------------
// Session: GET api/session, PUT api/session/language

export interface UnitSystem {
  /** As reported by Home Assistant, e.g. "°C" or "°F". */
  temperature: string;
  length: string;
  mass: string;
  volume: string;
  pressure: string;
  wind_speed: string;
}

export interface Household {
  /** IANA time zone of Home Assistant; all times are shown in it. */
  time_zone: string;
  /** Language of the Home Assistant configuration, the fallback after the browser. */
  language: string;
  unit_system: UnitSystem;
  /** Country of Home Assistant's general settings (ISO 3166-1 alpha-2, e.g. "DE"); decides
   *  the first day of the week in the UI. null when Home Assistant has none. */
  country: string | null;
}

export interface Session {
  /** The Home Assistant user signed in (through Ingress or, in direct mode, through
   *  Home-Mandate's own sign-in); always an administrator. */
  user: { id: string; name: string };
  /** Sent back in the X-HM-CSRF header on every request that changes something. */
  csrf_token: string;
  /** The user's language setting in Home-Mandate; null means browser language. */
  language: Language | null;
  household: Household;
  /** True in direct mode: signed in through Home-Mandate, so the UI offers to sign out. */
  sign_out: boolean;
}

export interface LanguageUpdate {
  language: Language | null;
}

// ---------------------------------------------------------------------------
// System: GET api/system – header, banners, overview, settings

export interface EmergencyStop {
  active: boolean;
  /** When it was switched on; null while off. */
  since: string | null;
  /** Name of the Home Assistant user who switched it on; null while off or if unknown. */
  by_name: string | null;
}

export interface ChainStatus {
  valid: boolean;
  /** seq of the first entry whose chain link fails; null when valid. */
  broken_at_seq: number | null;
  /** Last verification (every 10 minutes and on request); null before the first. */
  checked_at: string | null;
}

export interface SystemStatus {
  /** app: Home Assistant OS app (UI through Ingress); container: own container (UI in direct mode). */
  mode: 'app' | 'container';
  version: string;
  commit: string;
  /** Server clock, for countdowns that must not depend on the browser clock. */
  server_time: string;
  retention_days: number;
  /**
   * The installation's upper limit for an approval wait in seconds (app option
   * approval_timeout_seconds, HM_APPROVAL_TIMEOUT; 30–600). A mandate may only shorten it:
   * a longer mandate timeout is capped to it when a request is decided.
   */
  approval_timeout_seconds: number;
  /**
   * user_name: Home-Mandate's own Home Assistant user. commands: the fixed allowlist of
   * WebSocket commands it may send (internal/hass), shown under "Why admin rights?".
   */
  ha: { connected: boolean; since: string | null; version: string | null; user_name: string | null; commands: string[] };
  /** URL agents connect to; null without TLS (MCP only on localhost then). */
  mcp_url: string | null;
  /** renewal_failed: renewed files could not be taken over; the previous certificate is in use. */
  /** proxy: TLS ends at the reverse proxy in front (HM_PROXY), which holds the certificate. */
  tls: { present: boolean; valid_until: string | null; renewal_failed: boolean; proxy: boolean };
  emergency_stop: EmergencyStop;
  /** The server clock lies behind the newest audit entry: no request is decided (SPEC-v0 section 11.4). */
  clock_behind: boolean;
  /** Storing renames of Home Assistant fails since then (after a grace period); with overflow nothing is decided. */
  directory: { store_failing_since: string | null; overflow: boolean; renames_last_hour: number; rename_flood_threshold: number };
  chain: ChainStatus;
  /** Approvers set up; 0 means every approval request is denied at once. */
  approvers_configured: number;
  /** Certificate Transparency monitoring of the public name (issue #66). */
  ct: CTStatus;
}

// ---------------------------------------------------------------------------
// Certificate Transparency monitoring (issue #66, RELAY-v0 section 6.7): part of GET
// api/system; POST api/ct/acknowledge, POST api/ct/confirmations/<id>/answer.

/**
 * off: switched off (ct_watch, HM_CT_WATCH). not_applicable: the public URL has no public
 * https name (reason). active: it runs. unreadable: it runs, but its state could not be read.
 */
export type CTState = 'off' | 'not_applicable' | 'active' | 'unreadable';
export type CTReason = 'no_public_url' | 'no_tls' | 'ip_address' | 'not_public_name';

/** A confirmation of "This is mine" waiting for an approver, like a critical request. */
export interface CTPending {
  id: string;
  expires: string;
  requested_by: string;
  requested_by_name: string | null;
  /** Who may answer in the UI (Home Assistant user IDs); the others answer on their phone. */
  answerers: string[];
}

export interface CTCertificate {
  /** SHA-256 of the TBSCertificate without poison and SCT list, base64url: the certificate's identity. */
  digest: string;
  /** Names, issuer and serial come from a public log: untrusted text. */
  names: string[];
  issuer: string;
  serial: string;
  not_before: string;
  not_after: string;
  first_seen: string;
  /** alarm: valid now or later; past-exposure: expired since monitoring began; none: acknowledged. */
  result: 'alarm' | 'past-exposure' | 'none';
  acknowledged: { by: string; by_name: string | null; via: 'push' | 'ui'; at: string } | null;
  pending: CTPending | null;
}

export interface CTStatus {
  state: CTState;
  reason: CTReason | null;
  name: string | null;
  since: string | null;
  /** false: Home-Mandate cannot see its own certificate; every certificate needs an acknowledgement. */
  own_key_known: boolean;
  key_error: string | null;
  last_success: string | null;
  /** No query succeeded for 24 hours. */
  unavailable: boolean;
  sources: { name: string; last_success: string | null; last_failure: string | null; failure: string | null }[];
  certificates: CTCertificate[];
}

// ---------------------------------------------------------------------------
// Agents: GET api/agents, POST api/agents/revoke, POST api/agents/remove,
// POST api/revoked/remove
//
// Client IDs are often URLs. They travel in the body, never in the path: an encoded "/"
// (%2F) does not survive every proxy on the Ingress path unchanged.

export type AgentStatus = 'active' | 'revoked';

export interface Agent {
  client_id: string;
  /** Chosen by the human at admission; untrusted text, rendered escaped. */
  display_name: string;
  status: AgentStatus;
  created_at: string;
  /** Home Assistant user ID and name of whoever admitted the agent. */
  created_by: string;
  created_by_name: string | null;
  /** Last request of the agent (any decision); null if none yet. */
  last_active_at: string | null;
  /**
   * Client ID Metadata Document URL or the identifier the agent gave with a pairing code.
   * Untrusted; link it only through safeLink (./url.ts).
   */
  oauth_client: string;
  /** True only for a fetched and checked Client ID Metadata Document. */
  client_verified: boolean;
  /** Redirect URIs registered through OAuth (browser sign-in); empty for pairing codes. Untrusted. */
  redirect_uris: string[];
  /** When and by whom the agent was revoked; null while active. */
  revoked_at: string | null;
  revoked_by_name: string | null;
  /**
   * When and by whom the revoked agent was removed from the lists (issue #21); null while
   * listed. The UI hides removed agents unless asked; they stay revoked for good.
   * removed_by_name is null for the retention of Home-Mandate.
   */
  removed_at: string | null;
  removed_by_name: string | null;
  /**
   * The agent holds a valid token. False after an emergency stop until it signs in again
   * and is reconnected (issue #22), or once its tokens expired.
   */
  connected: boolean;
  /**
   * "dpop" once the agent's tokens are DPoP-bound (RFC 9449): they work only with a key that
   * stays with its client, for good. "none": Bearer tokens (issue #65).
   */
  binding: 'none' | 'dpop';
  /** Requests of the agent (any decision) on the current day in the household's time zone. */
  requests_today: number;
  /** Requests counted against the mandate's rate limit in the last 60 minutes. */
  actions_last_hour: number;
  /**
   * The agent's current mandate. A revoked mandate stays visible here; null only if the
   * agent never had one. An active agent with a revoked mandate may do nothing; it gets a
   * new mandate through POST api/mandates. max_actions_per_hour: the mandate's rate limit,
   * null without one; digest: of its current version (base for apply-template).
   */
  mandate: {
    id: string;
    name: string;
    status: MandateStatus;
    max_actions_per_hour: number | null;
    digest: string;
    /** The template the rules were last taken from; null if unknown. */
    rules_from: RulesFrom | null;
    /** Set once the revoked mandate was removed from the lists. */
    removed_at: string | null;
  } | null;
}

/** POST api/agents/revoke: revokes the agent, its tokens and its mandate at once. */
export interface AgentRevoke {
  client_id: string;
}

/**
 * POST api/agents/remove → Agent. Only a revoked agent is removed (otherwise "conflict"),
 * unless revoke is set: then an active agent is revoked first, in the same step (leftovers
 * after an emergency stop). mandates: remove its mandates too, each recorded on its own.
 */
export interface AgentRemove {
  client_id: string;
  revoke?: boolean;
  mandates?: boolean;
}

/** POST api/revoked/remove (no body): removes every revoked agent with its mandates and every revoked mandate. */
export interface RemovedCount {
  agents: number;
  mandates: number;
}

// ---------------------------------------------------------------------------
// Pairing by code inside the UI (decision D5): POST api/pairing/check,
// POST api/pairing/approve, POST api/pairing/deny. Wrong codes count towards the lock
// (5 per session, 30 per 10 minutes for everyone).

export interface PairingCode {
  /** As typed; the server ignores case, spaces and the dash ("BCDF-GHJK"). */
  code: string;
}

/** The agent waiting behind a code. */
export interface PairingCandidate {
  /**
   * Opaque ID of this pending request. Approve and deny send it back; if the code now
   * belongs to another request, the server answers "conflict" (the person saw a different agent).
   */
  pairing_id: string;
  /** Name the agent claims; untrusted. */
  claimed_name: string;
  /** OAuth client ID: verified metadata URL or the agent's free identifier. */
  client: string;
  client_verified: boolean;
  requested_at: string;
  expires_at: string;
  /** Network address the pairing request came from (decision G4); only shown here, not logged in the audit. */
  requested_from: string;
  /**
   * Existing agents of the same OAuth client without a valid token, e.g. after an
   * emergency stop (issue #22). The person may reconnect one instead of admitting a new
   * agent; nothing is preselected. Several assistants can share a client.
   */
  reconnect: ReconnectCandidate[];
}

export interface ReconnectCandidate {
  client_id: string;
  /** Chosen by a human at admission; untrusted text. */
  display_name: string;
  admitted_at: string;
  /** The agent's active mandate; null without one. */
  mandate: { id: string; name: string } | null;
}

/**
 * POST api/pairing/reconnect → Agent: gives the chosen agent new tokens instead of
 * admitting a new one (agent.reconnected). "conflict" if it is no longer offered.
 */
export interface PairingReconnect extends PairingDecision {
  client_id: string;
}

export interface PairingDecision extends PairingCode {
  /** From the check: the request the person looked at. */
  pairing_id: string;
}

export interface PairingApprove extends PairingDecision {
  /** Display name chosen by the human. */
  display_name: string;
  /** The template that becomes the agent's mandate. */
  template: string;
  /**
   * Digest of the template as the human saw it (TemplateSummary.digest). If the template
   * changed since, the server answers "conflict" and admits nothing: the human chooses again.
   */
  template_digest?: string;
  /** Name of the new mandate; default: the template name. */
  mandate_name?: string;
  /**
   * The separate confirmation (decision U9) for a template whose rules allow critical
   * actions without approval; without it the server answers "critical_confirmation_required".
   */
  confirm_critical?: boolean;
}

// ---------------------------------------------------------------------------
// Devices: GET api/devices – the catalog, for the mandate editor and the critical devices.
// PUT api/devices/critical {entity_id, critical} → 204; not_found for a device the catalog
// does not know, invalid_input names /entity_id or /critical.

/** Categories of SPEC-v0 section 5. */
export type Category =
  | 'light'
  | 'switch'
  | 'climate'
  | 'cover'
  | 'gate'
  | 'lock'
  | 'alarm'
  | 'camera'
  | 'media'
  | 'sensor'
  | 'scene'
  | 'script'
  | 'other'
  | 'fan'
  | 'valve'
  | 'vacuum'
  | 'siren'
  | 'number'
  | 'select';

/**
 * Namespaced extension category such as "paperless:document" (schema pattern). Allowed in
 * stored mandates; the editor shows such rules read-only and treats them as critical.
 */
export type ExtensionCategory = `${string}:${string}`;

export interface Area {
  /** Home Assistant area_id, or floor: and a floor_id for a floor, as used in mandate rules. */
  id: string;
  name: string;
  /** A floor of Home Assistant: a rule on it covers every area on the floor. */
  floor: boolean;
  /** The ID of the floor an area is on; null for a floor and an area without one. */
  floor_id: string | null;
}

export interface Device {
  entity_id: string;
  /** friendly_name from Home Assistant; untrusted text. */
  name: string;
  category: Category;
  /** The room (area of Home Assistant) of the device. */
  area: string | null;
  /** Its set of areas (SPEC-v0 section 3.4): the room and its floor; empty for none. */
  areas: string[];
  /** Actions of the category's vocabulary, sorted. */
  actions: string[];
  /** The household marked the device: every action except read is critical (SPEC-v0 section 4, step 5). */
  critical: boolean;
  /** Not marked, but its device class or name points to a door, a gate or a garage: the UI proposes marking it. */
  suggest_critical: boolean;
}

export interface DeviceCatalog {
  areas: Area[];
  devices: Device[];
}

// ---------------------------------------------------------------------------
// Mandates (specification schema/mandate-v0.schema.json)

export type Decision = 'allow' | 'ask' | 'deny';
/** Stored status; "not yet valid" and "expired" follow from the dates and the server time. */
export type MandateStatus = 'active' | 'revoked';
export type Weekday = 'mon' | 'tue' | 'wed' | 'thu' | 'fri' | 'sat' | 'sun';

/** `any` only on its own; otherwise at least one of entity_id, category, area. */
export type RuleResource =
  | { any: true; entity_id?: never; category?: never; area?: never }
  | ResourceFields;

type ResourceFields =
  | { entity_id: string; category?: Category | ExtensionCategory; area?: string; any?: never }
  | { entity_id?: string; category: Category | ExtensionCategory; area?: string; any?: never }
  | { entity_id?: string; category?: Category | ExtensionCategory; area: string; any?: never };

export interface Conditions {
  /** "HH:MM-HH:MM" in household local time; may cross midnight. */
  time_window?: string;
  weekdays?: Weekday[];
  /** Ranges of calendar dates in household local time, both ends inclusive (SPEC-v0 section 4.2). */
  dates?: { from: string; to: string }[];
}

/** Limits of a rule of its own, only with decision "allow" (SPEC-v0 sections 3.1 item 12 and 11.2). */
export interface RuleLimits {
  max_actions_per_hour?: number;
  max_actions_per_day?: number;
  /** "PT…H…M…S", 1 second to 24 hours. */
  min_interval?: string;
}

export interface Approval {
  /** ISO 8601 duration "PT…M…S", 10 s to 1 h. */
  timeout: string;
  /** Home Assistant user IDs. */
  approvers: string[];
}

export interface Rule {
  id: string;
  resource: RuleResource;
  /** Actions of the category's vocabulary or "*". */
  actions: string[];
  decision: Decision;
  conditions?: Conditions;
  /**
   * Only with decision "allow" and listed actions: per parameter of the action, limits
   * of an integer or the permitted values (one_of, SPEC-v0 section 4.5).
   */
  constraints?: Record<string, { min?: number; max?: number } | { one_of: (number | string)[] } | { none_of: (number | string)[] }>;
  /** Only with decision "ask". */
  approval?: Approval;
  /** Only with decision "allow"; needs the separate confirmation (confirm_critical). */
  allow_critical?: true;
  /** The rule matches only from this point in time on (SPEC-v0 section 4, step 2). */
  valid_from?: string;
  /** The rule matches only before this point in time; after its valid_from. */
  expires?: string;
  /** Only with decision "allow". */
  limits?: RuleLimits;
}

/**
 * The part of a mandate a human edits. The server adds type, id, principal, agent,
 * default ("deny"), created_by, created_at, issuer and version when it stores a version.
 */
export interface MandateDraft {
  rules: Rule[];
  approval: Approval;
  limits: { max_actions_per_hour: number };
  valid_from: string;
  expires?: string;
  /** Only false: audit mode, the mandate does not enforce the denials of its rules (SPEC-v0 section 4.6). */
  enforce?: false;
}

/** A stored mandate version, as in the schema. */
export interface MandateDocument extends MandateDraft {
  type: 'https://home-mandate.org/mandate/v0';
  id: string;
  principal: string;
  agent: { client_id: string; display_name: string };
  default: 'deny';
  created_by: string;
  created_at: string;
  /** This installation, with version (SPEC-v0 section 3.5); absent in mandates stored before versions existed. */
  issuer?: string;
  /** Counts up with every stored version of the mandate, also when one restores an earlier one. */
  version?: number;
}

/**
 * Where the rules of a mandate version came from (display only, never evaluated):
 * "template" (at admission, for a new mandate or applied later), "edit" (editor, command
 * line, a rename taken over), "unknown" for versions stored before origins were kept.
 */
export type VersionOrigin = 'template' | 'edit' | 'unknown';

/** The template whose rules a mandate last took over. */
export interface RulesFrom {
  /** Template name (base templates are shown by their title). */
  template: string;
  /** Digest of the template's content then (TemplateSummary.digest). */
  template_digest: string;
  /** When that version was stored. */
  at: string;
  /** A later version came from an edit. */
  edited_since: boolean;
}

export interface MandateSummary {
  id: string;
  /**
   * Display name (decision D2): Home-Mandate metadata next to the document, not part of
   * it, so the specification and the digest are untouched.
   */
  name: string;
  client_id: string;
  agent_display_name: string;
  status: MandateStatus;
  /** Digest of the current version. */
  digest: string;
  rule_count: number;
  valid_from: string;
  expires: string | null;
  max_actions_per_hour: number;
  updated_at: string;
  /**
   * Rules on devices or areas Home Assistant does not have (any more), e.g. after a rename
   * (decision H-E1: reported, never rewritten). Empty for a revoked mandate and while the
   * catalog is not loaded.
   */
  stale_references: StaleReference[];
  /** The template the rules were last taken from; null if unknown or never from one. */
  rules_from: RulesFrom | null;
  /**
   * Set once the revoked mandate was removed from the lists (issue #21, POST
   * api/mandates/{id}/remove). The UI hides it unless asked; it stays readable.
   */
  removed_at: string | null;
  /** The version in force does not enforce the denials of its rules (audit mode, SPEC-v0 section 4.6). */
  audit_mode: boolean;
  /** A version that switches audit mode on waits for a human's confirmation. */
  audit_mode_pending: boolean;
}

export interface StaleReference {
  /** Index of the rule in the mandate. */
  rule: number;
  rule_id: string;
  entity_id?: string;
  /** The entity the device was renamed to; the rule keeps applying to it until the rename is resolved. */
  renamed_to?: string;
  area?: string;
}

/**
 * GET api/renames: an entity Home Assistant renamed while active mandates still name a
 * former ID. Until a human takes it over (POST api/renames/apply {entity_id, formers,
 * confirm_critical?}) or dismisses it (POST api/renames/dismiss {entity_id, formers,
 * confirm: true}), those rules
 * keep applying to the entity and the stricter evaluation wins. Taking over a rule that
 * allows critical actions without approval needs the separate confirmation
 * ("critical_confirmation_required" otherwise).
 */
export interface Rename {
  entity_id: string;
  /** Name from Home Assistant, untrusted. */
  name: string;
  /** Former IDs, nearest first; sent back when resolving, so that a rename that arrived meanwhile is a conflict. */
  formers: string[];
  /** Former IDs another device has now: the rename cannot be taken over, only dismissed or edited by hand. */
  formers_in_use: string[];
  mandates: { id: string; name: string; rules: string[]; critical: boolean }[];
}

/**
 * GET api/area-moves: a device that left or entered an area that rules of active mandates
 * name (SPEC-v0 section 3.4). Those rules stopped or started applying to it. A human
 * dismisses it after looking (POST api/area-moves/dismiss {entity_id, current}).
 */
export interface AreaMove {
  entity_id: string;
  /** Name from Home Assistant, untrusted. */
  name: string;
  /** Areas when the move was found, and now; sent back when dismissing. */
  previous: string[];
  current: string[];
  moved_at: string;
  /** Active mandates with rules on an area the device left or entered. */
  mandates: { id: string; name: string; rules: string[] }[];
}

export interface MandateVersion {
  /**
   * Number of the version within its mandate, counted from 1 for the oldest. It tells
   * versions apart: the digest is a hash of the content, and in mandates stored before
   * versions existed a version that restores an earlier one repeats its digest.
   */
  number: number;
  digest: string;
  created_at: string;
  created_by: string;
  created_by_name: string | null;
  origin: VersionOrigin;
  /** Name and digest of the template, for origin "template" only. */
  template: string | null;
  template_digest: string | null;
}

/** GET api/mandates/{id}; versions newest first. A single version: GET api/mandates/{id}/versions/{number}. */
export interface MandateDetail {
  summary: MandateSummary;
  document: MandateDocument;
  versions: MandateVersion[];
  /** The version that switches audit mode on and waits for a confirmation; null if none. */
  pending: PendingAuditMode | null;
}

/**
 * A version of a mandate that switches audit mode on (SPEC-v0 section 11.6 item 4). It takes
 * effect only after a human confirmed exactly it: POST api/mandates/{id}/audit-mode/confirm
 * {digest}; POST api/mandates/{id}/audit-mode/discard drops it.
 */
export interface PendingAuditMode {
  digest: string;
  document: MandateDocument;
  proposed_by: string;
  proposed_by_name: string | null;
  proposed_at: string;
  /** When the proposal ends unconfirmed, 24 hours after proposed_at (SPEC-v0 section 11.6 item 4). */
  expires_at: string;
}

/**
 * POST api/mandates: a new mandate for an active agent without an active mandate, as a
 * copy of a template (like an admission). Answers "conflict" if the agent has one.
 */
export interface MandateCreate {
  client_id: string;
  template: string;
  /** Default: the agent's display name. */
  name?: string;
  /** As for PairingApprove: needed for a template with allow_critical rules (U9). */
  confirm_critical?: boolean;
}

/**
 * PUT api/mandates/{id}. base_digest is the digest of the version the edit started from;
 * if that is not the current version any more the server answers "conflict" and stores
 * nothing. confirm_critical must be true when the draft grants allow_critical that the
 * current version does not have (decision U9): an allow_critical rule that is new or
 * changed in any field; otherwise the answer is "critical_confirmation_required".
 * Revoked mandates cannot be edited ("conflict"). A rename alone stores no new version.
 * The server enforces all of this itself (internal/mandate Store.Update), whatever the
 * UI checked.
 */
export interface MandateUpdate {
  name: string;
  draft: MandateDraft;
  base_digest: string;
  confirm_critical?: boolean;
}

/**
 * POST api/mandates/{id}/apply-template (decision D3): the template's rules, approval and
 * limits become a new version of this mandate; dates and name stay. Same conflict and
 * U9 rules as an update.
 */
export interface ApplyTemplate {
  template: string;
  base_digest: string;
  /** Renames the mandate in the same request; without it the name stays. */
  name?: string;
  confirm_critical?: boolean;
}

/**
 * Answer of apply-template: "unchanged" when the template's rules, approval settings and
 * limits equal the current version, so no version was stored (a name is still taken).
 */
export interface ApplyTemplateResult extends MandateDetail {
  result: 'updated' | 'unchanged';
}

/** Reason codes of SPEC-v0 section 4.1. */
export type Reason =
  | 'no_mandate'
  | 'ambiguous_mandate'
  | 'invalid_mandate'
  | 'invalid_request'
  | 'unknown_resource'
  | 'unknown_category'
  | 'unknown_action'
  | 'revoked'
  | 'not_yet_valid'
  | 'expired'
  | 'no_match'
  | 'critical_demotion'
  | 'rule';

// ---------------------------------------------------------------------------
// Templates: GET api/templates, GET|PUT|DELETE api/templates/{name},
// PUT api/templates/{name}/hidden {hidden} → 204 (base templates only; not_found otherwise).
//
// Base templates ship with Home-Mandate (names starting with "hm-", reserved): they come
// first, in a fixed order, then the household's own templates by name. A base template is
// never changed or removed (builtin_template); it can be saved under a new name, and
// hidden: a hidden one is neither offered nor accepted at admission, for a new mandate or
// apply-template (invalid_input /template). In a template the approver "$approvers"
// (APPROVERS_PLACEHOLDER, mandate/placeholder.ts) stands for the human who admits the
// agent plus every approver set up; admission replaces it, and refuses with no_approvers
// when nobody is there. A mandate never contains it.

/** Text per UI language; empty for the household's own templates. */
export type LocalizedText = Partial<Record<Language, string>>;

export interface TemplateSummary {
  name: string;
  rule_count: number;
  /** null for base templates. */
  created_at: string | null;
  /** Home Assistant user ID; "" for base templates. */
  created_by: string;
  created_by_name: string | null;
  builtin: boolean;
  hidden: boolean;
  title: LocalizedText;
  description: LocalizedText;
  /** "sha256:<hex>" of the stored template; the base of the next change. */
  digest: string;
}

export interface Template extends TemplateSummary {
  draft: MandateDraft;
}

/**
 * GET api/templates/{name}/approvers: who may approve if the signed-in human admits an agent
 * with the template now – the people the approvers placeholder stands for (the human
 * first, then the approvers set up) and those the template names, each once – and how
 * requests reach each of them. Hidden or unknown templates are not_found.
 * name comes from Home Assistant (untrusted text; null if unknown); unknown: Home
 * Assistant could not be asked, never counted as reachable; service: Home-Mandate's own
 * user, never asked.
 * normal / critical: whether every approver list the template's rules can ask for ordinary
 * or critical actions has someone reachable (not_needed: the template asks for none).
 */
export type ApproverReach = ReachChannel | 'unknown';

export type ApprovalCoverage = 'not_needed' | 'reachable' | 'nobody' | 'unknown';

export interface TemplateApprover {
  user_id: string;
  name: string | null;
  normal: ApproverReach;
  critical: ApproverReach;
  self: boolean;
  service: boolean;
}

export interface TemplateApprovers {
  people: TemplateApprover[];
  normal: ApprovalCoverage;
  critical: ApprovalCoverage;
}

/**
 * PUT api/templates/{name}. base_digest: null for a new template, otherwise the digest the
 * edit started from; an outdated one, or null for a name that exists, is "conflict" and
 * stores nothing. A bad or reserved name ("hm-…") is invalid_input /name, a base template
 * builtin_template. confirm_critical as for MandateUpdate (U9). Answers the stored template.
 */
export interface TemplateUpdate {
  draft: MandateDraft;
  base_digest: string | null;
  confirm_critical?: boolean;
}

/**
 * GET api/templates/{name}/usage (#18): the active mandates of active agents whose rules
 * were last taken from the template. digest: the template's now.
 */
export interface TemplateUsage {
  name: string;
  digest: string;
  mandates: TemplateUser[];
}

export interface TemplateUser {
  mandate_id: string;
  /** Untrusted text, rendered escaped. */
  mandate_name: string;
  client_id: string;
  /** Untrusted text, rendered escaped. */
  agent_display_name: string;
  /** The mandate's current version: the base of taking the template over. */
  digest: string;
  /** When the rules were last taken from the template, and its digest then. */
  taken_at: string;
  template_digest: string;
  /** A later version came from an edit; taking the template over replaces it. */
  edited_since: boolean;
  /** Taking the template over as it is now would change nothing. */
  up_to_date: boolean;
}

/**
 * POST api/templates/{name}/apply (#18): the template as the human saw it (its digest;
 * another one is "conflict") becomes a new version of each target, at most 100, each with
 * the version the human saw. One confirm_critical covers every target that would gain a
 * rule allowing critical actions without approval; without it the answer is
 * critical_confirmation_required and no mandate changes.
 */
export interface TemplateRolloutRequest {
  template_digest: string;
  targets: { mandate_id: string; base_digest: string }[];
  confirm_critical?: boolean;
}

/**
 * Result per mandate: updated; unchanged (already equal, no version); conflict (changed
 * since it was seen); revoked (the mandate or its agent); not_found; failed (anything
 * else); skipped (not attempted: the request neared its time limit, nothing stored). Each
 * mandate changed alone: one refused holds back no other.
 */
export type RolloutResult = 'updated' | 'unchanged' | 'conflict' | 'revoked' | 'not_found' | 'failed' | 'skipped';

export interface TemplateRollout {
  /** In the order of the targets. digest: the mandate's current version, null if unknown. */
  results: { mandate_id: string; result: RolloutResult; digest: string | null }[];
}

// ---------------------------------------------------------------------------
// Settings: GET|PUT api/settings – defaults for new templates and mandates

export interface Defaults {
  /** "PT…M…S"; capped by the server's HM_APPROVAL_TIMEOUT. */
  approval_timeout: string;
  max_actions_per_hour: number;
  /**
   * Also a neutral note in Home Assistant's notification bell while a request waits
   * (decision F2 B2): no agent, device or reason in it, removed when the request ends.
   */
  bell: boolean;
}

// ---------------------------------------------------------------------------
// Approval requests: GET api/approvals – open ones and the recent history (newest first)

export type ApprovalOutcome = 'approved' | 'rejected' | 'timeout' | 'invalid_response' | 'cancelled';

/**
 * Why a request ended before anyone answered (outcome cancelled, SPEC-v0 section 11.1 item
 * 8): the agent withdrew it, the agent or its mandate was revoked, the emergency stop, or
 * Home-Mandate was restarted (interrupted).
 */
export type ApprovalCause = 'withdrawn' | 'revoked' | 'emergency_stop' | 'interrupted';

/** One service data field of a request, e.g. brightness=100 %; sorted by name by the server. */
export interface ApprovalParam {
  name: string;
  /** The value as text, sanitized by the server like the push; untrusted. */
  value: string;
}

export interface ApprovalRequest {
  id: string;
  agent: { client_id: string; display_name: string };
  entity_id: string;
  device_name: string;
  area: string | null;
  action: string;
  critical: boolean;
  /** The agent's claim, sanitized by the server; untrusted. */
  reason: string | null;
  /**
   * Service data the action would be called with, as the push shows it (security review S1);
   * empty for none. The UI shows every field before an approval.
   */
  params: ApprovalParam[];
  /** Names of the approvers the request reached (any channel). */
  recipients: string[];
  /**
   * The device's state when the request was made, as the push shows it (SPEC-v0 11.1 item
   * 10); the action is executed only while it holds. Null or absent when unknown. Untrusted.
   */
  state?: string | null;
  /**
   * The mandate is in audit mode and would deny the request by this rule, but a matching
   * rule asks, so a human confirms first (SPEC-v0 sections 4.6 and 11.1 item 2). The
   * agent is never told. Null or absent for every other request. Cleaned by the server.
   */
  would_deny_rule?: string | null;
  created_at: string;
  expires_at: string;
  /**
   * The signed-in person may answer this request here now (decision F2): an approver of
   * it with the UI channel, and for a critical action with UI for critical actions too.
   * The server checks again when the answer comes.
   */
  can_answer: boolean;
}

export interface ApprovalHistoryEntry {
  /** seq of the audit entry. */
  seq: number;
  agent: { client_id: string; display_name: string };
  entity_id: string;
  device_name: string;
  action: string;
  outcome: ApprovalOutcome;
  /** Only with cancelled: why the request ended before an answer. */
  cause?: ApprovalCause;
  by_name: string | null;
  /** Channel of the answer (decision F2); absent without an answer by a person. */
  via?: 'push' | 'ui';
  /**
   * Why an approved request was not executed, from a fixed list of the server: the error of
   * a failed action (outcome_unknown: whether it happened is unknown) or the reason it was
   * refused after the approval (approval_stale, mandate_changed). Absent if it was executed.
   */
  error?: string;
  created_at: string;
  answered_at: string;
}

export interface Approvals {
  open: ApprovalRequest[];
  /** Up to 50 most recent. */
  history: ApprovalHistoryEntry[];
}

/**
 * GET api/approvals/{id}: the page of one request that every notification links to (issue
 * #53). open: the person is one of its approvers and sees it as on the list. closed: it
 * was answered or has ended; everyone sees only the outcome, never who answered; executing
 * while an approved action is carried out, error as in the history if it was not.
 * unavailable: anything else alike (not an approver, unknown, or deleted after a day), so
 * the page tells nothing about requests of others.
 */
export type ApprovalPage =
  | { status: 'open'; request: ApprovalRequest }
  | { status: 'closed'; outcome: ApprovalOutcome; cause?: ApprovalCause; executing?: boolean; error?: string }
  | { status: 'unavailable' };

/**
 * POST api/approvals/{id}/answer: an answer given in the UI (decision F2). The server
 * checks again that the signed-in person may answer this request here now; for an unknown
 * or ended request and for one the person may not answer it says not_found alike, so IDs
 * cannot be probed. Answers the closed request.
 */
export interface ApprovalAnswer {
  approve: boolean;
}

// ---------------------------------------------------------------------------
// Audit log: GET api/audit, POST api/audit/verify (specification audit-v0)

export type AuditEvent =
  | 'decision'
  | 'mandate.created'
  | 'mandate.updated'
  | 'mandate.revoked'
  | 'mandate.removed'
  | 'mandate.proposed'
  | 'mandate.discarded'
  | 'agent.registered'
  | 'agent.revoked'
  | 'agent.reconnected'
  | 'agent.removed'
  | 'emergency_stop.activated'
  | 'emergency_stop.released'
  | 'auth.rejected'
  | 'log.truncated'
  | 'log.checkpoint'
  | 'directory.changed'
  | 'template.changed'
  | 'approver.changed'
  | 'config.changed'
  | 'log.exported'
  // audit/v1 (SPEC-v0 sections 9.2 and 11.7)
  | 'agent.bound'
  | 'credentials.withdrawn'
  | 'cert.unexpected'
  | 'cert.acknowledged'
  | 'ct.status';

/** A change of the resource directory (SPEC-v0 section 11.4). */
export type DirectoryChange = 'critical_marked' | 'critical_unmarked' | 'renamed' | 'rename_applied' | 'rename_dismissed';

/** A change of a template (SPEC-v0 section 9.1): stored without previous_digest is a new one. */
export type TemplateChange = 'stored' | 'removed' | 'hidden' | 'shown';

/** A change of the approvers (SPEC-v0 section 11.1). */
export type ApproverChange = 'added' | 'removed';

export type ResultStatus = 'executed' | 'denied' | 'failed';
export type DeniedBy = 'mandate' | 'approval' | 'rate_limit' | 'emergency_stop' | 'authentication' | 'audit';

/** Why a sign-in, a token or an answer was rejected (auth.rejected, audit/v1). */
export type AuthReason =
  | 'unknown'
  | 'expired'
  | 'withdrawn'
  | 'revoked'
  | 'audience'
  | 'client'
  | 'proof'
  | 'replay'
  | 'unbound_refused'
  | 'second_key'
  | 'not_approver'
  | 'other';

export type ConfigSetting =
  | 'timezone'
  | 'clock_check'
  | 'checkpoint_key'
  | 'public_origin'
  | 'remote_access'
  | 'unbound_tokens'
  | 'server_key'
  | 'trusted_proxy';

/** The state of Certificate Transparency monitoring an audit entry records (ct.status). */
export type CTMonitoring = 'ok' | 'limited' | 'unavailable';

export interface AuditEntry {
  id: string;
  seq: number;
  recorded_at: string;
  event: AuditEvent;
  actor?: { kind: 'user' | 'agent' | 'system'; id: string; name?: string };
  agent?: { client_id: string; display_name?: string };
  request?: {
    time: string;
    timezone?: string;
    /** critical: the household marked the device (SPEC-v0 section 4, step 5). */
    /** areas: the set of areas of the device (SPEC-v0 section 3.4). */
    resource: { entity_id: string; category?: string; areas?: string[]; critical?: boolean };
    action: string;
    /** Parameters of the action that were evaluated: integers in the units of the vocabulary, or strings. */
    parameters?: Record<string, number | string>;
  };
  /**
   * version: number of the mandate version with this digest; name: the mandate's display
   * name, also of a removed one (both added by the API, not part of the chain; F4).
   */
  mandate?: { id: string; digest: string; previous_digest?: string; version?: number; name?: string };
  /**
   * enforced: false only for a deny of a mandate in audit mode that was not enforced (SPEC-v0 section 4.6);
   * confirm: true only with it, when a matching ask rule required a confirmation first (section 9.1).
   */
  evaluation?: { decision: Decision; reason: Reason; rule_id: string | null; approval_timeout?: string; enforced?: false; confirm?: true };
  /** via: the channel the answer came through, push or ui (decision F2). */
  approval?: { outcome: ApprovalOutcome; cause?: ApprovalCause; by?: string; by_name?: string; via?: 'push' | 'ui'; at: string };
  result?: { status: ResultStatus; denied_by?: DeniedBy; error?: string; duration_ms?: number };
  truncated?: { up_to_seq: number; last_digest: string };
  /** directory.changed: the device, and for a rename its former ID. */
  directory?: { change: DirectoryChange; entity_id: string; previous_entity_id?: string };
  /** template.changed: the template's name and digests, never its content. */
  template?: { change: TemplateChange; name: string; digest?: string; previous_digest?: string };
  /** approver.changed: the person's user ID; name added by the API, not part of the chain. */
  approver?: { change: ApproverChange; id: string; name?: string };
  /** auth.rejected (audit/v1): why. */
  auth?: { reason: AuthReason };
  /** agent.bound, or auth.rejected for second_key: the key (JWK thumbprint). */
  binding?: { method: 'dpop'; jkt: string };
  /** credentials.withdrawn: whose tokens and why. */
  credentials?: { scope: 'all' | 'agent'; cause: 'emergency_stop' | 'public_origin' | 'user' | 'refresh_reuse' | 'bound' };
  /** cert.unexpected (all members) and cert.acknowledged (digest or public_key alone); names and issuer are untrusted. */
  certificate?: {
    digest?: string;
    status?: 'alarm' | 'not_yet_valid' | 'past_exposure';
    names?: string[];
    issuer?: string;
    public_key?: string;
    not_before?: string;
    not_after?: string;
    logged?: string;
  };
  /** ct.status: the state of monitoring. */
  ct?: { status: CTMonitoring; previous_status?: CTMonitoring };
  /** config.changed: without value the setting was removed. */
  config?: { setting: ConfigSetting; value?: string; previous_value?: string };
  /** log.exported: the range of the export; absent, it contained every earlier entry. */
  exported?: { from_seq: number; to_seq: number };
  /** Digest of this entry and of the one before (technical details). */
  digest: string;
  prev: string | null;
}

/** Filter "decision" values: the three decisions, plus "default" for reason no_match. */
/** not_enforced: the denies a mandate in audit mode did not enforce (SPEC-v0 section 4.6). */
export type DecisionFilter = Decision | 'default' | 'not_enforced';

export interface AuditQuery {
  /** Entries with seq below this value; omitted for the newest. */
  before?: number;
  /** 1–100, default 50. */
  limit?: number;
  since?: string;
  until?: string;
  agent?: string;
  /** Exact entity_id or area_id. */
  device?: string;
  /**
   * Search text (at most 100 characters after cleaning; empty means none). Matches entries
   * whose entity_id, area_id, agent name or client_id, or whose device or area name in the
   * current catalog contains it, ignoring case. Combined with the other filters by AND.
   */
  q?: string;
  /** decision: requests only; admin: everything else. */
  group?: 'decision' | 'admin';
  event?: AuditEvent;
  decisions?: DecisionFilter[];
}

/** Newest first; next_before is null on the last page; total counts all matches of the filter, regardless of the cursor. */
export interface AuditPage {
  entries: AuditEntry[];
  next_before: number | null;
  total: number;
}

export interface AuditVerification extends ChainStatus {
  /** Entries checked by this run. */
  checked: number;
}

// ---------------------------------------------------------------------------
// Approvers: GET api/approvers, PUT|DELETE api/approvers/{user_id},
// POST api/approvers/{user_id}/test (sends a test notification, no actions in it;
// answers with ApproverTestResult, or unavailable if it went to no device).
// A change names the version of the approvers it is based on (PUT: base_version in the
// body, DELETE: ?base_version=); the first change wins, a later one based on an older
// version is answered with "conflict" and stores nothing. PUT answers with the list, or with
// 204 if the change is stored but the list could not be read after it.

/** A phone or computer with the Home Assistant app, as a change of an approver names it. */
export interface ApproverDeviceUpdate {
  /** Service name without "notify.", e.g. "mobile_app_pixel_9". */
  service: string;
  /** Also critical requests (unlocking etc.); off for devices that ask for no unlocking (decision F2). */
  critical: boolean;
  /**
   * The administrator's choice of the phone: the binding of its candidate. Without it a
   * device the person has keeps its phone, and a new one gets the candidate's.
   */
  binding?: string;
}

/**
 * What the server finds behind a device now (issue #297); only ok gets requests.
 * platform.ChannelState.
 */
export type DeviceState = 'ok' | 'missing' | 'ambiguous' | 'changed' | 'no_device' | 'unsupported' | 'needs_choice' | 'unknown';

/**
 * A device of an approver as the server lists it; a change takes only its service and
 * critical, and binding for a choice of the phone (ApproverDeviceUpdate).
 */
export interface ApproverDevice {
  service: string;
  critical: boolean;
  state: DeviceState;
  /** The phone's name in Home Assistant now (untrusted text); null if not known or too long. */
  name: string | null;
  /** For ambiguous: the registry ID of another phone that has or may have the service. */
  blocked_by?: string;
  /**
   * Opaque ID of the phone stored, left out while none is. The candidate with the same
   * binding is the same phone, for changed under the service it has now.
   */
  binding?: string;
}

/** A device that can be added, or that shows why it cannot (state other than ok). */
export interface CandidateDevice {
  service: string;
  name: string;
  suggest_critical: boolean;
  owner_user_id: string | null;
  state: Extract<DeviceState, 'ok' | 'ambiguous' | 'no_device' | 'unsupported'>;
  ambiguous: boolean;
  /** Opaque ID of the phone, only with state ok; see ApproverDeviceUpdate. */
  binding?: string;
}

/**
 * Someone who answers approval requests (decision F2): on each of up to five devices, and
 * if ui is set also in the Home-Mandate UI (administrators only), there for critical
 * requests only with ui_critical. At least one channel.
 */
export interface Approver {
  user_id: string;
  name: string;
  devices: ApproverDevice[];
  ui: boolean;
  ui_critical: boolean;
  /** null means the household language. */
  language: Language | null;
  /**
   * How requests reach the person, computed by the server from the channels and the admin
   * role now (decision S9); the UI does not recompute it. push: a device gets it; ui: only
   * in Home-Mandate, seen only while it is open; none: not at all; unknown: nothing else
   * reaches them, and a device could not be checked now, so nothing is sent to it. What
   * critical requests reach, normal ones reach too.
   */
  reach: { normal: ApproverReach; critical: ApproverReach };
}

export type ReachChannel = 'push' | 'ui' | 'none';

export interface ApproverCandidates {
  /** People from person.* with a Home Assistant user; is_admin decides whether the UI channel is offered. */
  people: { user_id: string; name: string; is_admin: boolean }[];
  /**
   * Devices with the Home Assistant app. suggest_critical comes from the device registry:
   * on only for iOS, which asks for unlocking before a notification button counts; off for
   * Android, the Mac app and anything unknown (decision S11).
   * name is Home Assistant's device name (untrusted text; the app's user can set it).
   * owner_user_id: the Home Assistant user the app is signed in with; null if unknown.
   */
  devices: CandidateDevice[];
}

export interface ApproverList {
  approvers: Approver[];
  candidates: ApproverCandidates;
  /** Version of the approvers, the base of the next change. */
  version: string;
}

/** What a test notification did, per stored device; at least one is sent if there are devices. */
export interface ApproverTestResult {
  devices: { service: string; state: DeviceState; sent: boolean }[];
}

/** PUT api/approvers/{user_id} (with base_version), no other fields; a binding that is no longer the candidate's is a conflict; invalid_input names /devices, /ui, /ui_critical or /base_version. */
export interface ApproverUpdate {
  devices: ApproverDeviceUpdate[];
  ui: boolean;
  ui_critical: boolean;
  language: Language | null;
}

// ---------------------------------------------------------------------------
// Emergency stop: PUT api/emergency-stop {active, revoke_tokens?} → EmergencyStop (state: api/system)

// ---------------------------------------------------------------------------
// Live events: WebSocket api/events (decision D6). Server → client only; the client sends
// exactly one message after opening, {"csrf": "<token>"}. The server answers an accepted
// token with a "system" event and closes with 4419 on a wrong token or 4403 when the user
// is no longer an administrator (checked every 60 s). Events carry what changed; for
// lists the UI reloads through the REST endpoints.

export type ServerEvent =
  | { type: 'system'; system: SystemStatus }
  | { type: 'approval.opened'; request: ApprovalRequest }
  | { type: 'approval.closed'; id: string; entry: ApprovalHistoryEntry }
  | { type: 'audit.appended'; seq: number }
  | { type: 'agents.changed' }
  | { type: 'mandates.changed'; id: string }
  | { type: 'templates.changed' }
  /** The approvers changed, or what their devices show (state, name, binding): load the list again. */
  | { type: 'approvers.changed' }
  | { type: 'devices.changed' }
  | { type: 'settings.changed' };

// ---------------------------------------------------------------------------
// Errors: every non-2xx answer has this body; no internal details.

export type ApiErrorCode =
  | 'unauthenticated'
  | 'forbidden'
  | 'csrf_invalid'
  | 'not_found'
  | 'conflict'
  | 'invalid_input'
  | 'invalid_mandate'
  | 'critical_confirmation_required'
  | 'builtin_template'
  | 'no_approvers'
  | 'own_proposal'
  | 'pairing_code_invalid'
  | 'pairing_code_expired'
  | 'pairing_locked'
  | 'too_large'
  | 'rate_limited'
  | 'unavailable'
  | 'internal';

export interface ApiErrorBody {
  code: ApiErrorCode;
  /** JSON pointer into the request body for invalid_input/invalid_mandate, e.g. "/draft/rules/2/actions". */
  field?: string;
  /** Seconds until a pairing lock or rate limit ends. */
  retry_after?: number;
}
