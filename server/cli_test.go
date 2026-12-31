// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/spec"
	specaudit "github.com/home-mandate/spec/audit"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// cli runs commands against one temporary data directory in container mode.
type cli struct {
	t       *testing.T
	envVars map[string]string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &cli{t: t, envVars: map[string]string{
		"HM_HA_URL":   "ws://localhost:1/api/websocket",
		"HM_HA_TOKEN": "test-token",
		"HM_DATA_DIR": dir,
		"HM_MCP_ADDR": "127.0.0.1:0",
	}}
}

func (c *cli) env(stdin string) (Env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return Env{
		Getenv:   func(k string) string { return c.envVars[k] },
		ReadFile: os.ReadFile,
		Stat:     os.Stat,
		Unsetenv: func(string) error { return nil },
		Stdin:    strings.NewReader(stdin),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, &stdout, &stderr
}

func (c *cli) run(stdin string, args ...string) (int, string, string) {
	c.t.Helper()
	e, stdout, stderr := c.env(stdin)
	code := run(context.Background(), args, e)
	return code, stdout.String(), stderr.String()
}

func (c *cli) mustRun(stdin string, args ...string) string {
	c.t.Helper()
	code, out, errOut := c.run(stdin, args...)
	if code != ExitOK {
		c.t.Fatalf("%v: exit %d\nstdout: %s\nstderr: %s", args, code, out, errOut)
	}
	return out
}

// register admits an agent directly in the store, as the OAuth admission does; the
// administration commands cannot add agents.
func (c *cli) register(name string) string {
	c.t.Helper()
	s, err := openTestStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		c.t.Fatal(err)
	}
	defer s.store.Close()
	a, err := s.agents.Register(context.Background(), name, localAdmin)
	if err != nil {
		c.t.Fatal(err)
	}
	return a.ClientID
}

func field(t *testing.T, out, key string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + key + `=(\S+)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no %s in %q", key, out)
	}
	return m[1]
}

func mandateFor(t *testing.T, household, clientID string) string {
	t.Helper()
	data, err := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(data, &doc)
	doc["principal"] = household
	doc["agent"] = map[string]any{"client_id": clientID, "display_name": "Voice assistant"}
	out, _ := json.Marshal(doc)
	return string(out)
}

// tamper changes the first audit entry behind the store's back.
func tamper(path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`UPDATE audit_log SET entry = replace(entry, '"display_name":"A"', '"display_name":"Z"') WHERE seq = 1`)
	return err
}

func TestAgentAndMandateLifecycle(t *testing.T) {
	c := newCLI(t)

	household := strings.TrimSpace(c.mustRun("", "household"))
	if !regexp.MustCompile(`^household:hm-[0-9a-f]{12}$`).MatchString(household) {
		t.Fatalf("household = %q", household)
	}

	clientID := c.register("Voice assistant")
	if list := c.mustRun("", "agent", "list"); !strings.Contains(list, clientID) || !strings.Contains(list, "active") {
		t.Errorf("agent list: %q", list)
	}

	path := filepath.Join(t.TempDir(), "mandate.json")
	if err := os.WriteFile(path, []byte(mandateFor(t, household, clientID)), 0o600); err != nil {
		t.Fatal(err)
	}
	out := c.mustRun("", "mandate", "import", path)
	if field(t, out, "id") != "m-voice-assistant" || !strings.HasPrefix(field(t, out, "digest"), "sha256:") {
		t.Errorf("mandate import: %q", out)
	}
	// From stdin, unchanged: same digest.
	if again := c.mustRun(mandateFor(t, household, clientID), "mandate", "import", "-"); field(t, again, "digest") != field(t, out, "digest") {
		t.Errorf("reimport changed the digest: %q", again)
	}
	if list := c.mustRun("", "mandate", "list"); !strings.Contains(list, "m-voice-assistant") || !strings.Contains(list, clientID) {
		t.Errorf("mandate list: %q", list)
	}

	c.mustRun("", "mandate", "revoke", "m-voice-assistant")
	c.mustRun("", "agent", "revoke", clientID)
	if list := c.mustRun("", "agent", "list"); !strings.Contains(list, "revoked") {
		t.Errorf("agent list after revoke: %q", list)
	}

	if out := c.mustRun("", "audit", "verify"); !strings.Contains(out, "valid") {
		t.Errorf("audit verify: %q", out)
	}
	if out := c.mustRun("", "audit", "accept-clock"); !strings.Contains(out, "no longer count for the clock check") {
		t.Errorf("accept-clock = %q", out)
	}
	export := c.mustRun("", "audit", "export")
	if strings.Count(export, "\n") != 4 {
		t.Errorf("audit export (agent.registered, mandate.created, mandate.revoked, agent.revoked):\n%s", export)
	}
	// Every export is recorded with what it contained, by the local administrator (SPEC-v0
	// section 13); the next export has that entry too.
	again := c.mustRun("", "audit", "export")
	if strings.Count(again, "\n") != 5 || !strings.Contains(again, `"event":"log.exported"`) ||
		!strings.Contains(again, `"exported":{"from_seq":1,"to_seq":4}`) || !strings.Contains(again, `"id":"local-admin"`) {
		t.Errorf("second audit export:\n%s", again)
	}
}

func TestAuditVerifyReportsABrokenChain(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	c.register("B")
	if err := tamper(filepath.Join(c.envVars["HM_DATA_DIR"], databaseFile)); err != nil {
		t.Fatal(err)
	}
	code, out, _ := c.run("", "audit", "verify")
	if code != ExitFailure || !strings.Contains(out, "broken at seq 2") {
		t.Errorf("audit verify = %d, %q", code, out)
	}
}

// forgeTruncation deletes the beginning of the audit log behind the gateway's back and
// accounts for it with a log.truncated entry, which needs no key. With checkpoints, the
// log had a checkpoint before.
func forgeTruncation(t *testing.T, c *cli, checkpoints bool) {
	t.Helper()
	ctx := context.Background()
	dir := c.envVars["HM_DATA_DIR"]
	s, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	// Later entries two hours after the existing ones, so that only those are deleted and
	// a checkpoint after them stays.
	later := time.Now().Add(2 * time.Hour)
	s.log.SetClock(func() time.Time { return later })
	if checkpoints {
		if err := attachSigner(ctx, s, keyPath(dir, c.envVars[envAuditKeyFile]), true); err != nil {
			t.Fatal(err)
		}
		if _, err := s.log.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
		s.log.SetSigner(nil)
	}
	if _, err := s.log.Append(ctx, audit.Entry{Event: audit.EventEmergencyStopActivated, Actor: &localAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Truncate(ctx, later.Add(-time.Hour), audit.Actor{Kind: audit.ActorSystem, ID: "retention"}); err != nil {
		t.Fatal(err)
	}
}

// audit verify says where the log starts and whether a verified checkpoint covers a
// deleted beginning; without one, verify fails.
func TestAuditVerifyReportsTheTruncation(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	out := c.mustRun("", "audit", "verify")
	if field(t, out, "first_seq") != "1" || field(t, out, "truncation") != "none" {
		t.Errorf("audit verify of a whole log: %q", out)
	}

	forgeTruncation(t, c, false)
	code, out, _ := c.run("", "audit", "verify")
	if code != ExitFailure || field(t, out, "truncation") != "unanchored" || field(t, out, "first_seq") == "1" ||
		!strings.Contains(out, "without a verified checkpoint") {
		t.Errorf("unanchored truncation: exit %d, %q", code, out)
	}

	c = newCLI(t)
	c.register("A")
	forgeTruncation(t, c, true)
	code, out, _ = c.run("", "audit", "verify")
	if code != ExitFailure || field(t, out, "truncation") != "tampered" || !strings.Contains(out, "broken at seq") {
		t.Errorf("truncation behind the checkpoints: exit %d, %q", code, out)
	}
}

func TestCommandErrors(t *testing.T) {
	c := newCLI(t)
	tests := []struct {
		args []string
		code int
	}{
		{[]string{"agent"}, ExitUsage},
		{[]string{"agent", "fly"}, ExitUsage},
		{[]string{"agent", "add", "--name", "x"}, ExitUsage}, // agents are admitted via OAuth only
		{[]string{"emergency-stop"}, ExitUsage},
		{[]string{"approver"}, ExitUsage},
		{[]string{"approver", "add", "4d5e6f", "mobile_app_pixel,telegram_family"}, ExitUsage}, // Companion App devices only
		{[]string{"approver", "add", "u1"}, ExitUsage},
		{[]string{"approver", "add", "u1", "notify.x"}, ExitUsage}, // not a Companion App device: refused before the database
		{[]string{"approver", "add", "u1", "mobile_app_a,mobile_app_a"}, ExitFailure},
		{[]string{"approver", "add", "u1", ","}, ExitUsage},
		{[]string{"approver", "add", "u1", "mobile_app_a:critical"}, ExitUsage},
		{[]string{"approver", "add", "u1", "mobile_app_a:no-critical:no-critical"}, ExitUsage},
		{[]string{"approver", "remove", "none"}, ExitFailure},
		{[]string{"emergency-stop", "maybe"}, ExitUsage},
		{[]string{"emergency-stop", "on", "now"}, ExitUsage},
		{[]string{"agent", "revoke"}, ExitUsage},
		{[]string{"agent", "revoke", "hm-client:nobody-00000000"}, ExitFailure},
		{[]string{"mandate"}, ExitUsage},
		{[]string{"mandate", "import"}, ExitUsage},
		{[]string{"mandate", "import", "/does/not/exist.json"}, ExitFailure},
		{[]string{"mandate", "revoke", "m-none"}, ExitFailure},
		{[]string{"mandate", "template"}, ExitUsage},
		{[]string{"mandate", "template", "import", "x"}, ExitUsage},
		{[]string{"mandate", "template", "remove", "none"}, ExitFailure},
		{[]string{"mandate", "template", "import", "Bad Name", "-"}, ExitFailure},
		{[]string{"audit"}, ExitUsage},
		{[]string{"audit", "rewrite"}, ExitUsage},
		{[]string{"household", "extra"}, ExitUsage},
		{[]string{"frobnicate"}, ExitUsage},
	}
	for _, tt := range tests {
		code, _, stderr := c.run("", tt.args...)
		if code != tt.code {
			t.Errorf("%v: exit %d, want %d (stderr %q)", tt.args, code, tt.code, stderr)
		}
	}
	code, _, _ := c.run("{", "mandate", "import", "-")
	if code != ExitFailure {
		t.Errorf("import of malformed JSON: exit %d", code)
	}
}

func TestAdministrationNeedsNoHomeAssistantCredentials(t *testing.T) {
	c := newCLI(t)
	c.envVars["HM_HA_URL"], c.envVars["HM_HA_TOKEN"] = "", ""
	if code, _, stderr := c.run("", "agent", "list"); code != ExitOK {
		t.Errorf("agent list without HA credentials: exit %d, %s", code, stderr)
	}
	c.envVars["HM_DATA_DIR"] = "relative"
	if code, _, stderr := c.run("", "agent", "list"); code != ExitFailure || !strings.Contains(stderr, "HM_DATA_DIR") {
		t.Errorf("relative data dir: exit %d, %s", code, stderr)
	}
}

func TestImportLimitsTheFileSize(t *testing.T) {
	c := newCLI(t)
	path := filepath.Join(t.TempDir(), "huge.json")
	if err := os.WriteFile(path, []byte(`{"x":"`+strings.Repeat("a", 300<<10)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c.run("", "mandate", "import", path); code != ExitFailure || !strings.Contains(stderr, "too large") {
		t.Errorf("exit %d, %s", code, stderr)
	}
}

func TestEmergencyStopCommand(t *testing.T) {
	c := newCLI(t)
	if out := c.mustRun("", "emergency-stop", "status"); strings.TrimSpace(out) != "emergency stop: off" {
		t.Errorf("status = %q", out)
	}
	if out := c.mustRun("", "emergency-stop", "on"); !strings.Contains(out, "activated") {
		t.Errorf("on = %q", out)
	}
	if out := c.mustRun("", "emergency-stop", "on"); !strings.Contains(out, "already on") {
		t.Errorf("second on = %q", out)
	}
	if out := c.mustRun("", "emergency-stop", "status"); strings.TrimSpace(out) != "emergency stop: on" {
		t.Errorf("status = %q", out)
	}
	if out := c.mustRun("", "emergency-stop", "off"); !strings.Contains(out, "released") {
		t.Errorf("off = %q", out)
	}
	if out := c.mustRun("", "emergency-stop", "on", "--revoke-tokens"); !strings.Contains(out, "all tokens revoked") {
		t.Errorf("on --revoke-tokens = %q", out)
	}
	c.mustRun("", "emergency-stop", "off")
	export := c.mustRun("", "audit", "export")
	if !strings.Contains(export, `"event":"emergency_stop.activated"`) || !strings.Contains(export, `"event":"emergency_stop.released"`) ||
		!strings.Contains(export, `"id":"local-admin"`) {
		t.Errorf("audit export:\n%s", export)
	}
}

func TestTemplateCommands(t *testing.T) {
	c := newCLI(t)
	household := strings.TrimSpace(c.mustRun("", "household"))
	c.mustRun(mandateFor(t, household, "hm-client:placeholder-00000000"), "mandate", "template", "import", "voice-assistant", "-")
	base := "hm-read-only\tbase template\nhm-light-climate\tbase template\nhm-voice-cautious\tbase template\n"
	if out := c.mustRun("", "mandate", "template", "list"); !strings.HasPrefix(out, base+"voice-assistant\t") || !strings.Contains(out, "local-admin") {
		t.Errorf("template list = %q", out)
	}
	c.mustRun("", "mandate", "template", "remove", "voice-assistant")
	if out := c.mustRun("", "mandate", "template", "list"); out != base {
		t.Errorf("template list after remove = %q", out)
	}
	if code, _, _ := c.run("", "mandate", "template", "remove", "hm-read-only"); code == 0 {
		t.Error("a base template was removed")
	}
	if code, _, _ := c.run(mandateFor(t, household, "hm-client:placeholder-00000000"), "mandate", "template", "import", "hm-read-only", "-"); code == 0 {
		t.Error("a base template was overwritten")
	}
}

func TestApproverCommands(t *testing.T) {
	c := newCLI(t)
	c.mustRun("", "approver", "add", "1a2b3c", "mobile_app_pixel_9,mobile_app_mac:no-critical", "de")
	c.mustRun("", "approver", "add", "4d5e6f", "mobile_app_iphone")
	out := c.mustRun("", "approver", "list")
	if out != "1a2b3c\tnotify.mobile_app_mac:no-critical,notify.mobile_app_pixel_9\tde\t-\n4d5e6f\tnotify.mobile_app_iphone\thousehold\t-\n" {
		t.Errorf("approver list = %q", out)
	}
	// The UI channel is set in the UI only (administrators); adding devices on the
	// command line keeps it.
	e, _, _ := c.env("")
	s, err := openState(context.Background(), commandLine(e))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.approvers.Put(context.Background(), approval.Approver{UserID: "4d5e6f", Devices: []approval.Device{{Channel: phoneChannel("mobile_app_iphone"), Critical: true}},
		UI: true, UICritical: true}, localAdmin); err != nil {
		t.Fatal(err)
	}
	_ = s.store.Close()
	c.mustRun("", "approver", "add", "4d5e6f", "mobile_app_ipad")
	if out := c.mustRun("", "approver", "list"); !strings.Contains(out, "4d5e6f\tnotify.mobile_app_ipad\thousehold\tui+critical\n") {
		t.Errorf("UI channel lost: %q", out)
	}
	c.mustRun("", "approver", "remove", "1a2b3c")
	if out := c.mustRun("", "approver", "list"); strings.Contains(out, "1a2b3c") {
		t.Errorf("after remove: %q", out)
	}
}

// "mandate check" tells before an update of the specification which stored mandates and
// templates would deny everything afterwards.
func TestMandateCheck(t *testing.T) {
	c := newCLI(t)
	clientID := c.register("Voice assistant")
	household := strings.TrimSpace(c.mustRun("", "household"))
	c.mustRun(mandateFor(t, household, clientID), "mandate", "import", "-")
	if out := c.mustRun("", "mandate", "check"); !strings.Contains(out, "ok") {
		t.Errorf("check on valid mandates: %q", out)
	}
	db, err := sql.Open("sqlite", filepath.Join(c.envVars["HM_DATA_DIR"], databaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE mandate_versions SET document = replace(document, '"default"', '"unknown_member":1,"default"')`); err != nil {
		t.Fatal(err)
	}
	code, out, _ := c.run("", "mandate", "check")
	if code != ExitFailure || !strings.Contains(out, "m-voice-assistant") || !strings.Contains(out, clientID) {
		t.Errorf("check with an invalid mandate: exit %d, %q", code, out)
	}
	if code, _, _ := c.run("", "mandate", "check", "extra"); code != ExitUsage {
		t.Errorf("check with an argument: exit %d", code)
	}
}

// "audit key" prints what a verifier outside this device needs; "audit verify" says how
// far the log is anchored by checkpoints.
func TestAuditKeyAndAnchoredVerify(t *testing.T) {
	c := newCLI(t)
	c.register("Voice assistant")
	c.createKey()
	key := c.mustRun("", "audit", "key")
	logID := field(t, key, "log_id")
	if len(logID) != 36 || !strings.Contains(key, `"kty": "OKP"`) || strings.Contains(key, `"d"`) {
		t.Fatalf("audit key: %q", key)
	}
	out := c.mustRun("", "audit", "verify")
	if field(t, out, "log_id") != logID || field(t, out, "anchored_up_to") != "0" || field(t, out, "entries") == "0" {
		t.Errorf("audit verify: %q", out)
	}
	if again := c.mustRun("", "audit", "key"); again != key {
		t.Error("the key or the log ID changed between two calls")
	}
	if err := os.Chmod(filepath.Join(c.envVars["HM_DATA_DIR"], auditKeyFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := c.run("", "audit", "verify"); code != ExitFailure || !strings.Contains(errOut, "audit checkpoint key") {
		t.Errorf("key file readable by others: exit %d, %q", code, errOut)
	}
}

// createKey creates the key of the checkpoints, as serve does on its first start.
func (c *cli) createKey() {
	c.t.Helper()
	ctx := context.Background()
	s, err := openTestStore(ctx, c.envVars["HM_DATA_DIR"])
	if err != nil {
		c.t.Fatal(err)
	}
	defer s.store.Close()
	if err := attachSigner(ctx, s, keyPath(c.envVars["HM_DATA_DIR"], c.envVars[envAuditKeyFile]), true); err != nil {
		c.t.Fatal(err)
	}
}

// The issuer of the mandates (SPEC-v0 section 3.5) is created once and never changes:
// a mandate with a version only follows one of the same issuer.
func TestTheMandateIssuerStaysTheSame(t *testing.T) {
	dir := t.TempDir()
	issuers := make([]string, 2)
	for i := range issuers {
		s, err := openTestStore(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		issuers[i], err = mandateIssuer(context.Background(), s.store)
		_ = s.store.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if !regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(issuers[0]) ||
		issuers[0] != issuers[1] {
		t.Errorf("issuers = %v", issuers)
	}
}

// Template and approver changes on the command line are in the audit log with local-admin
// as actor, once per change; unchanged and refused changes are not. audit verify and the
// export include them, and the export verifies with the specification.
func TestTemplateAndApproverCommandsAreAudited(t *testing.T) {
	c := newCLI(t)
	household := strings.TrimSpace(c.mustRun("", "household"))
	doc := mandateFor(t, household, "hm-client:placeholder-00000000")
	c.mustRun(doc, "mandate", "template", "import", "voice-assistant", "-")
	c.mustRun(doc, "mandate", "template", "import", "voice-assistant", "-") // unchanged
	c.mustRun("", "mandate", "template", "remove", "voice-assistant")
	c.mustRun("", "approver", "add", "1a2b3c", "mobile_app_pixel_9")
	c.mustRun("", "approver", "add", "1a2b3c", "mobile_app_mac") // other devices: still the same approver
	c.mustRun("", "approver", "remove", "1a2b3c")
	for _, refused := range [][]string{
		{"mandate", "template", "remove", "voice-assistant"},
		{"mandate", "template", "remove", "hm-read-only"},
		{"approver", "remove", "1a2b3c"},
		{"approver", "add", "4d5e6f", "Not A Service"},
		{"approver", "add", "4d5e6f", "telegram_family"},
	} {
		if code, _, _ := c.run("", refused...); code == ExitOK {
			t.Errorf("%v succeeded", refused)
		}
	}
	if out := c.mustRun("", "audit", "verify"); !strings.HasPrefix(out, "audit log valid\n") || field(t, out, "entries") != "4" {
		t.Errorf("audit verify = %q", out)
	}
	export := c.mustRun("", "audit", "export")
	var lines [][]byte
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(export), "\n") {
		lines = append(lines, []byte(line))
		var e struct {
			Event    string            `json:"event"`
			Actor    map[string]string `json:"actor"`
			Template map[string]string `json:"template"`
			Approver map[string]string `json:"approver"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.Event == "log.checkpoint" {
			continue
		}
		if e.Actor["kind"] != "user" || e.Actor["id"] != "local-admin" {
			t.Errorf("actor = %v", e.Actor)
		}
		got = append(got, e.Event+" "+e.Template["change"]+e.Approver["change"])
	}
	want := []string{"template.changed stored", "template.changed removed", "approver.changed added", "approver.changed removed"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("entries = %v, want %v", got, want)
	}
	if r, err := specaudit.Verify(lines); err != nil || !r.Valid {
		t.Errorf("spec verifier = %+v, %v", r, err)
	}
}

// Removing revoked agents and mandates on the command line, audited as local-admin
// (needs a specification with mandate.removed and agent.removed, v0.1.0-alpha.3).
func TestRemoveCommands(t *testing.T) {
	c := newCLI(t)
	household := strings.TrimSpace(c.mustRun("", "household"))
	clientID := c.register("Voice assistant")
	c.mustRun(mandateFor(t, household, clientID), "mandate", "import", "-")
	if code, _, stderr := c.run("", "mandate", "remove", "m-voice-assistant"); code != ExitFailure || !strings.Contains(stderr, "not revoked") {
		t.Errorf("remove active mandate = %d %q", code, stderr)
	}
	if code, _, stderr := c.run("", "agent", "remove", clientID); code != ExitFailure || !strings.Contains(stderr, "not revoked") {
		t.Errorf("remove active agent = %d %q", code, stderr)
	}
	c.mustRun("", "mandate", "revoke", "m-voice-assistant")
	if out := c.mustRun("", "mandate", "remove", "m-voice-assistant"); !strings.Contains(out, "removed") {
		t.Errorf("mandate remove = %q", out)
	}
	if list := c.mustRun("", "mandate", "list"); !strings.Contains(list, "m-voice-assistant\tremoved\t") {
		t.Errorf("mandate list: %q", list)
	}
	c.mustRun("", "agent", "revoke", clientID)
	if out := c.mustRun("", "agent", "remove", "--with-mandates", clientID); !strings.Contains(out, "removed agent "+clientID) {
		t.Errorf("agent remove = %q", out)
	}
	if list := c.mustRun("", "agent", "list"); !strings.Contains(list, clientID+"\tremoved\t") {
		t.Errorf("agent list: %q", list)
	}
	other := c.register("Other")
	c.mustRun("", "agent", "revoke", other)
	if out := c.mustRun("", "agent", "remove", "--all-revoked"); !strings.Contains(out, "removed 1 agents and 0 mandates") {
		t.Errorf("remove all revoked = %q", out)
	}
	export := c.mustRun("", "audit", "export")
	if strings.Count(export, `"event":"mandate.removed"`) != 1 || strings.Count(export, `"event":"agent.removed"`) != 2 ||
		strings.Contains(export, `"kind":"system"`) {
		t.Errorf("audit export:\n%s", export)
	}
	if out := c.mustRun("", "audit", "verify"); !strings.Contains(out, "valid") {
		t.Errorf("audit verify: %q", out)
	}
	for _, args := range [][]string{
		{"agent", "remove"},
		{"agent", "remove", "--all-revoked", clientID},
		{"agent", "remove", "--with-mandates"},
		{"agent", "remove", "--unknown", clientID},
		{"mandate", "remove"},
		{"mandate", "remove", "a", "b"},
	} {
		if code, _, _ := c.run("", args...); code != ExitUsage {
			t.Errorf("%v: exit %d, want usage", args, code)
		}
	}
	if code, _, _ := c.run("", "mandate", "remove", "m-none"); code != ExitFailure {
		t.Errorf("remove unknown mandate: exit %d", code)
	}
}

// approver list shows a phone of Home Assistant as its notify service, as before; a
// channel of another adapter or kind with adapter, kind and address.
func TestDevicesText(t *testing.T) {
	devices := []approval.Device{
		{Channel: phoneChannel("mobile_app_iphone"), Critical: true},
		{Channel: phoneChannel("mobile_app_mac")},
		{Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "anna@example"}, Critical: true},
	}
	if got, want := commandLine(Env{}).devicesText(devices), "notify.mobile_app_iphone,notify.mobile_app_mac:no-critical,other/push/anna@example"; got != want {
		t.Errorf("devicesText = %q, want %q", got, want)
	}
	if got := commandLine(Env{}).devicesText(nil); got != "-" {
		t.Errorf("no devices = %q", got)
	}
}

// Gateway step 6b: an approver added on the command line is a person with a login of
// Home Assistant's adapter, under the same ID; removing the approver keeps the person.
// The command line itself is no person: it never stands for the approvers placeholder.
func TestApproverAddMakesAPerson(t *testing.T) {
	c := newCLI(t)
	c.mustRun("", "approver", "add", "1a2b3c", "mobile_app_pixel_9")
	c.mustRun("", "approver", "remove", "1a2b3c")
	e, _, _ := c.env("")
	s, err := openState(context.Background(), commandLine(e))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.store.Close() }()
	ctx := context.Background()
	for _, tc := range []struct {
		id   string
		want bool
	}{{"1a2b3c", true}, {localAdmin.ID, false}} {
		if ok, err := s.persons.IsPerson(ctx, tc.id); err != nil || ok != tc.want {
			t.Errorf("IsPerson(%q) = %v, %v; want %v", tc.id, ok, err, tc.want)
		}
	}
	if s.persons.SignInSource() != adapterName {
		t.Errorf("sign-in source %q", s.persons.SignInSource())
	}
}

// The command line's own actor cannot be made an approver: it would become a person and
// stand for the approvers placeholder in the command line's admissions.
func TestApproverAddRefusesTheCommandLine(t *testing.T) {
	c := newCLI(t)
	if code, out, errOut := c.run("", "approver", "add", localAdmin.ID, "mobile_app_pixel_9"); code == ExitOK {
		t.Fatalf("added: %s %s", out, errOut)
	}
	e, _, _ := c.env("")
	s, err := openState(context.Background(), commandLine(e))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.store.Close() }()
	if list, err := s.approvers.List(context.Background()); err != nil || len(list) != 0 {
		t.Errorf("approvers = %v, %v", list, err)
	}
}

// The command line runs without Home Assistant (#297): it cannot tell whether a service
// is a phone, so a service of no phone or of two phones is stored unbound, and the
// gateway binds it on its first look at the device registry (F5) or shows the device as
// no_device or ambiguous. A phone already bound keeps its binding when it is added again,
// and a bound phone is listed like any other.
func TestApproverAddStartsTheDevicesAfresh(t *testing.T) {
	c := newCLI(t)
	ctx := context.Background()
	e, _, _ := c.env("")
	s, err := openState(ctx, commandLine(e))
	if err != nil {
		t.Fatal(err)
	}
	bound := phoneChannel("mobile_app_pixel_9")
	bound.Binding = "dev-pixel"
	waiting := approval.Device{Channel: phoneChannel("mobile_app_tablet"), NeedsChoice: true}
	if err := s.approvers.Put(ctx, approval.Approver{UserID: "1a2b3c", Devices: []approval.Device{{Channel: bound, Critical: true}, waiting}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	_ = s.store.Close()
	if out := c.mustRun("", "approver", "list"); out != "1a2b3c\tnotify.mobile_app_pixel_9,notify.mobile_app_tablet:no-critical\thousehold\t-\n" {
		t.Errorf("approver list = %q", out)
	}
	// The output stays as it was; the devices given are stored without a binding, to be
	// bound at their first resolution by the gateway (a replacement phone of the same
	// name, after the old one went away).
	if out := c.mustRun("", "approver", "add", "1a2b3c", "mobile_app_pixel_9,mobile_app_tablet:no-critical"); out != "" {
		t.Errorf("approver add = %q", out)
	}
	if s, err = openState(ctx, commandLine(e)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.store.Close() }()
	list, err := s.approvers.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("approvers = %v, %v", list, err)
	}
	want := []approval.Device{{Channel: phoneChannel("mobile_app_pixel_9"), Critical: true}, {Channel: phoneChannel("mobile_app_tablet")}}
	if got := list[0].Devices; !slices.Equal(got, want) {
		t.Errorf("devices = %+v", got)
	}
}
