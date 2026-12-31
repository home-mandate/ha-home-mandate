// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The transcript holds what every command prints, on which stream, and how it exits:
// testdata/transcript.golden, which -update-transcript writes anew.
var updateTranscript = flag.Bool("update-transcript", false, "write testdata/transcript.golden from what the commands do now")

// changing are the parts of an output that differ from run to run.
var changing = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`urn:uuid:[0-9a-f-]{36}`), "UUID"},
	{regexp.MustCompile(`(hm-client:[a-z]+)-[0-9a-f]+`), "$1-ID"},
	{regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`), "UUID"},
	{regexp.MustCompile(`sha256:[0-9a-f]{64}|sha-256:[A-Za-z0-9_=-]+`), "DIGEST"},
	{regexp.MustCompile(`\d{4}-\d\d-\d\dT[0-9:.]+Z`), "TIME"},
	{regexp.MustCompile(`"(kid|x)": "[^"]+"`), `"$1": "KEY"`},
	{regexp.MustCompile(`household:hm-[0-9a-f]+`), "HOUSEHOLD"},
	{regexp.MustCompile(`uid \d+ \(gid \d+\)|chown \d+:\d+`), "OWNER"},
}

// transcript runs commands and writes down what they do.
type transcript struct {
	*cli
	dir string
	out strings.Builder
}

func (r *transcript) command(stdin string, args ...string) {
	code, out, errOut := r.run(stdin, args...)
	text := fmt.Sprintf("$ %s\nexit %d\n", strings.Join(args, " "), code) + stream("out", out) + stream("err", errOut)
	text = strings.ReplaceAll(text, r.dir, "DIR")
	for _, c := range changing {
		text = c.pattern.ReplaceAllString(text, c.with)
	}
	r.out.WriteString(text + "\n")
}

// stream is the output s with name before every line.
func stream(name, s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		b.WriteString(name + "| " + strings.TrimSuffix(line, "\n") + "\n")
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		b.WriteString(name + "| (no end of line)\n")
	}
	return b.String()
}

func (r *transcript) each(commands ...string) {
	for _, c := range commands {
		r.command("", strings.Fields(c)...)
	}
}

// usageErrors are commands refused for their form, one for each text.
var usageErrors = []string{
	"--unlock", "--version=maybe", "serve now", "household extra", "frobnicate", "-h", "-version", "-version household", "agent", "agent fly", "agent revoke", "agent remove", "agent remove --all", "agent remove --with-mandates",
	"emergency-stop", "emergency-stop maybe", "emergency-stop on now", "approver", "approver add u1", "approver add u1 telegram_family", "approver add u1 mobile_app_a:critical", "approver add u1 ,", "approver add u1 mobile_app_a, de",
	"approver list all", "mandate", "mandate fly", "mandate import", "mandate revoke", "mandate remove", "mandate remove -x", "mandate check all", "mandate template", "mandate template import x", "audit", "audit rewrite", "audit verify now",
}

func TestCommandTranscript(t *testing.T) {
	c := newCLI(t)
	r := &transcript{cli: c, dir: filepath.Dir(c.envVars["HM_DATA_DIR"])}
	r.each(usageErrors...)
	r.each("agent list", "approver list", "mandate list", "mandate check", "mandate template list", "emergency-stop status", "audit verify", "audit key", "audit accept-clock", "household")
	light, lock := r.register("A"), r.register("lock")
	r.each("agent list", "approver add 4d5e6f mobile_app_pixel de", "approver add 4d5e6f mobile_app_pixel,mobile_app_mac:no-critical", "approver add 1a2b3c mobile_app_tablet en", "approver list",
		"approver add 1a2b3c mobile_app_a,mobile_app_a", "approver add 1a2b3c mobile_app_a fr", "approver add command-line mobile_app_a", "approver remove 1a2b3c", "approver remove none", "approver list",
		"emergency-stop on", "emergency-stop on", "emergency-stop status", "emergency-stop off", "emergency-stop off", "emergency-stop on --revoke-tokens", "emergency-stop off",
		"mandate import /does/not/exist.json", "mandate revoke m-none", "mandate remove m-none", "agent revoke hm-client:nobody", "agent remove hm-client:nobody", "agent remove "+light)
	household := strings.TrimSpace(r.mustRun("", "household"))
	for _, client := range []string{light, lock} {
		r.command(mandateFor(t, household, client), "mandate", "import", "-")
	}
	r.command("{", "mandate", "import", "-")
	r.command(mandateFor(t, household, light), "mandate", "template", "import", "voice", "-")
	r.command("{}", "mandate", "template", "import", "Bad Name", "-")
	id := strings.Fields(r.mustRun("", "mandate", "list"))[0]
	r.each("mandate list", "mandate check", "mandate template list", "mandate template remove voice", "mandate template remove none", "mandate remove "+id, "mandate revoke "+id, "mandate remove "+id, "mandate list",
		"agent revoke "+light, "agent remove "+light, "agent remove --with-mandates "+light, "agent revoke "+lock, "agent remove --all-revoked", "agent remove --all-revoked", "agent list", "mandate list")
	r.createKey()
	r.each("audit key", "audit verify", "audit accept-clock")
	code, export, errOut := r.run("", "audit", "export")
	fmt.Fprintf(&r.out, "$ audit export\nexit %d\n%d lines, %q\n\n", code, strings.Count(export, "\n"), errOut)
	r.failures()
	r.compare()
}

// failures are commands on a data directory that cannot be used.
func (r *transcript) failures() {
	data := r.envVars["HM_DATA_DIR"]
	if err := tamper(filepath.Join(data, databaseFile)); err != nil {
		r.t.Fatal(err)
	}
	r.each("audit verify")
	if err := os.Remove(filepath.Join(data, auditKeyFile)); err != nil {
		r.t.Fatal(err)
	}
	r.envVars[envAuditKeyFile] = r.dir
	r.each("household")
	r.envVars[envAuditKeyFile] = filepath.Join(r.dir, "other")
	r.each("household")
	for _, dir := range []string{"relative", r.dir + "/missing/data"} {
		r.envVars["HM_DATA_DIR"] = dir
		r.each("household", "agent fly", "approver add u1 telegram_family")
	}
	// Nothing but the data directory and the key file is read.
	r.envVars = map[string]string{"HM_DATA_DIR": data, "HM_HA_URL": "x", "HM_LOG_LEVEL": "x", "HM_PUBLIC_URL": "x"}
	r.each("household")
}

func (r *transcript) compare() {
	const golden = "testdata/transcript.golden"
	if *updateTranscript {
		if err := os.WriteFile(golden, []byte(r.out.String()), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	data, err := os.ReadFile(golden)
	if err != nil {
		r.t.Fatal(err)
	}
	got, want := strings.Split(r.out.String(), "\n$ "), strings.Split(string(data), "\n$ ")
	if len(got) != len(want) || len(got) < 100 {
		r.t.Fatalf("%d commands, %d in %s", len(got), len(want), golden)
	}
	for i := range got {
		if got[i] != want[i] {
			r.t.Errorf("command %d\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}
