// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func migration(sql string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("-- +goose Up\n" + sql + "\n")}
}

func openRaw(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	if err := prepareFiles(path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(driverName, dataSourceName(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestMigrateRejectsInvalidSequences(t *testing.T) {
	tests := []struct {
		name string
		fsys fstest.MapFS
	}{
		{"no migrations", fstest.MapFS{}},
		{"gap", fstest.MapFS{
			"0001_a.sql": migration("CREATE TABLE a (x);"),
			"0003_c.sql": migration("CREATE TABLE c (x);"),
		}},
		{"does not start at 1", fstest.MapFS{"0002_b.sql": migration("CREATE TABLE b (x);")}},
		{"invalid name", fstest.MapFS{"0001-a.sql": migration("CREATE TABLE a (x);")}},
		{"upper case name", fstest.MapFS{"0001_A.sql": migration("CREATE TABLE a (x);")}},
		{"short version", fstest.MapFS{"1_a.sql": migration("CREATE TABLE a (x);")}},
		{"duplicate version", fstest.MapFS{
			"0001_a.sql": migration("CREATE TABLE a (x);"),
			"0001_b.sql": migration("CREATE TABLE b (x);"),
		}},
		{"unexpected file", fstest.MapFS{
			"0001_a.sql": migration("CREATE TABLE a (x);"),
			"README.md":  &fstest.MapFile{Data: []byte("x")},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := migrate(context.Background(), openRaw(t), tt.fsys)
			if !errors.Is(err, ErrMigrationSequence) {
				t.Errorf("error = %v, want ErrMigrationSequence", err)
			}
		})
	}
}

func TestMigrateRollsBackFailingMigration(t *testing.T) {
	db := openRaw(t)
	fsys := fstest.MapFS{
		"0001_a.sql": migration("CREATE TABLE a (x);"),
		"0002_b.sql": migration("CREATE TABLE b (x);\nINSERT INTO missing VALUES (1);"),
	}

	if err := migrate(context.Background(), db, fsys); err == nil {
		t.Fatal("migrate succeeded, want error")
	}

	if !tableExists(t, db, "a") {
		t.Error("migration 1 was not kept")
	}
	if tableExists(t, db, "b") {
		t.Error("failing migration 2 was not rolled back")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM migration_checksums WHERE version = 2`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("checksum recorded for failed migration")
	}
}

func TestMigrateDetectsChangedMigration(t *testing.T) {
	db := openRaw(t)
	ctx := context.Background()
	if err := migrate(ctx, db, fstest.MapFS{"0001_a.sql": migration("CREATE TABLE a (x);")}); err != nil {
		t.Fatal(err)
	}

	err := migrate(ctx, db, fstest.MapFS{"0001_a.sql": migration("CREATE TABLE a (x, y);")})
	if !errors.Is(err, ErrMigrationChanged) {
		t.Errorf("error = %v, want ErrMigrationChanged", err)
	}
}

func TestMigrateRefusesDowngrade(t *testing.T) {
	db := openRaw(t)
	ctx := context.Background()
	two := fstest.MapFS{
		"0001_a.sql": migration("CREATE TABLE a (x);"),
		"0002_b.sql": migration("CREATE TABLE b (x);"),
	}
	if err := migrate(ctx, db, two); err != nil {
		t.Fatal(err)
	}

	err := migrate(ctx, db, fstest.MapFS{"0001_a.sql": two["0001_a.sql"]})
	if !errors.Is(err, ErrDatabaseTooNew) {
		t.Errorf("error = %v, want ErrDatabaseTooNew", err)
	}
}

func TestMigrateAppliesNewMigrationsIncrementally(t *testing.T) {
	db := openRaw(t)
	ctx := context.Background()
	one := fstest.MapFS{"0001_a.sql": migration("CREATE TABLE a (x);")}
	if err := migrate(ctx, db, one); err != nil {
		t.Fatal(err)
	}
	two := fstest.MapFS{
		"0001_a.sql": one["0001_a.sql"],
		"0002_b.sql": migration("CREATE TABLE b (x);"),
	}
	if err := migrate(ctx, db, two); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, two); err != nil {
		t.Fatalf("repeated migrate: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT count(*) FROM migration_checksums`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 || !tableExists(t, db, "b") {
		t.Errorf("checksums = %d, table b = %v; want 2, true", n, tableExists(t, db, "b"))
	}
}

func TestMigrateRecordsMissingChecksumOfAppliedMigration(t *testing.T) {
	db := openRaw(t)
	ctx := context.Background()
	fsys := fstest.MapFS{"0001_a.sql": migration("CREATE TABLE a (x);")}
	if err := migrate(ctx, db, fsys); err != nil {
		t.Fatal(err)
	}
	// Simulates a crash between applying a migration and recording its checksum.
	if _, err := db.Exec(`DELETE FROM migration_checksums`); err != nil {
		t.Fatal(err)
	}

	if err := migrate(ctx, db, fsys); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM migration_checksums`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("checksums = %d, want 1", n)
	}
}

func TestEmbeddedMigrationsAreValid(t *testing.T) {
	if _, err := readMigrations(embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
}

// upTo returns the embedded migrations up to and including version.
func upTo(t *testing.T, version int) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	entries, err := fs.ReadDir(embeddedMigrations(), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries[:version] {
		data, err := fs.ReadFile(embeddedMigrations(), e.Name())
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = &fstest.MapFile{Data: data}
	}
	return out
}

// Migration 8 (decision F2) keeps every approver's phone as their first device, with
// critical requests; the UI channel starts switched off, and the database refuses
// ui_critical without ui.
func TestApproverChannelsMigrationKeepsPhones(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 7)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approvers (user_id, notify_service, language, created_at)
		VALUES ('u1', 'mobile_app_pixel', 'de', '2026-10-01T00:00:00Z'), ('u2', 'mobile_app_iphone', '', '2026-10-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	// Since 0026 the notify service is the address of a push channel of Home Assistant.
	rows, err := db.Query(`SELECT a.user_id, d.adapter || '/' || d.kind || '/' || d.address, a.language, a.ui, a.ui_critical, d.critical
		FROM approvers a JOIN approver_devices d USING (user_id) ORDER BY a.user_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var user, service, lang string
		var ui, uiCritical, critical int
		if err := rows.Scan(&user, &service, &lang, &ui, &uiCritical, &critical); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %q ui=%d ui_critical=%d critical=%d", user, service, lang, ui, uiCritical, critical))
	}
	// The phones of before keep critical requests; the UI starts switched off.
	if want := []string{`u1 hass/push/mobile_app_pixel "de" ui=0 ui_critical=0 critical=1`, `u2 hass/push/mobile_app_iphone "" ui=0 ui_critical=0 critical=1`}; !slices.Equal(got, want) {
		t.Errorf("after migration %q, want %q", got, want)
	}
	if _, err := db.Exec(`UPDATE approvers SET ui_critical = 1 WHERE user_id = 'u1'`); err == nil {
		t.Error("ui_critical without ui accepted")
	}
	if _, err := db.Exec(`UPDATE approvers SET ui = 1, ui_critical = 1 WHERE user_id = 'u1'`); err != nil {
		t.Errorf("ui with ui_critical refused: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM approvers WHERE user_id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM approver_devices WHERE user_id = 'u1'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("devices of a removed approver: %d, %v", n, err)
	}
}

// Migration 9 rebuilds the mandate tables without losing anything, keeps the foreign
// keys, allows a new mandate after a revoked one and still refuses two active mandates
// of one agent; the audit columns and the search table work under trusted_schema(0).
func TestUIMigrationKeepsMandates(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 8)); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO agents (client_id, display_name, status, created_at, created_by) VALUES ('hm-client:a', 'A', 'active', 't', 'u')`,
		`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
			VALUES ('m-a', 'hm-client:a', 'revoked', 'sha256:1', 60, 't1', 't2')`,
		`INSERT INTO mandate_versions (mandate_id, digest, document, created_at, created_by) VALUES ('m-a', 'sha256:1', '{}', 't1', 'u')`,
		`INSERT INTO audit_log (seq, recorded_at, event, entry, digest) VALUES (1, 't', 'decision',
			'{"agent":{"client_id":"hm-client:a"},"request":{"resource":{"entity_id":"light.x","area":"k"}},"evaluation":{"decision":"deny","reason":"no_match"}}', 'd')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	var id, status, name string
	var limit, versions int
	if err := db.QueryRow(`SELECT m.id, m.status, m.name, m.max_actions_per_hour, (SELECT count(*) FROM mandate_versions v WHERE v.mandate_id = m.id)
		FROM mandates m`).Scan(&id, &status, &name, &limit, &versions); err != nil {
		t.Fatal(err)
	}
	if id != "m-a" || status != "revoked" || name != "" || limit != 60 || versions != 1 {
		t.Errorf("mandate after migration: %s %s %q %d %d", id, status, name, limit, versions)
	}
	// A second mandate of the agent after the revoked one: allowed once, not twice active.
	if _, err := db.Exec(`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
		VALUES ('m-a-2', 'hm-client:a', 'active', 'sha256:2', 60, 't', 't')`); err != nil {
		t.Errorf("new mandate after a revoked one: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
		VALUES ('m-a-3', 'hm-client:a', 'active', 'sha256:3', 60, 't', 't')`); err == nil {
		t.Error("second active mandate of one agent accepted")
	}
	// Foreign keys survived the rebuild.
	if _, err := db.Exec(`INSERT INTO mandate_versions (mandate_id, digest, document, created_at, created_by) VALUES ('m-none', 'x', '{}', 't', 'u')`); err == nil {
		t.Error("version of an unknown mandate accepted")
	}
	if _, err := db.Exec(`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
		VALUES ('m-b', 'hm-client:nobody', 'active', 'x', 1, 't', 't')`); err == nil {
		t.Error("mandate of an unknown agent accepted")
	}
	// The column of the single area is gone with migration 19 (sets of areas).
	var client, entity, decision string
	if err := db.QueryRow(`SELECT client_id, entity_id, decision FROM audit_log WHERE seq = 1`).Scan(&client, &entity, &decision); err != nil {
		t.Fatal(err)
	}
	if client != "hm-client:a" || entity != "light.x" || decision != "default" {
		t.Errorf("audit columns: %s %s %s", client, entity, decision)
	}
	if _, err := db.Exec(`INSERT INTO audit_search (seq, text) VALUES (1, 'x')`); err != nil {
		t.Errorf("search row: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO audit_search (seq, text) VALUES (2, 'x')`); err == nil {
		t.Error("search row without its entry accepted")
	}
}

// Migration 14 keeps where the rules of a version came from: versions stored before have
// no known origin; a version from a template names it and its digest, an edit names none.
func TestMandateVersionOriginMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 13)); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO agents (client_id, display_name, status, created_at, created_by) VALUES ('hm-client:a', 'A', 'active', 't', 'u')`,
		`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
			VALUES ('m-a', 'hm-client:a', 'active', 'sha256:1', 60, 't1', 't2')`,
		`INSERT INTO mandate_versions (mandate_id, digest, document, created_at, created_by) VALUES ('m-a', 'sha256:1', '{}', 't1', 'u')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	var origin, name, digest string
	if err := db.QueryRow(`SELECT origin, template_name, template_digest FROM mandate_versions`).Scan(&origin, &name, &digest); err != nil {
		t.Fatal(err)
	}
	if origin != "unknown" || name != "" || digest != "" {
		t.Errorf("old version after migration: origin %q, template %q %q", origin, name, digest)
	}
	insert := func(origin, name, digest string) error {
		_, err := db.Exec(`INSERT INTO mandate_versions (mandate_id, digest, document, created_at, created_by, origin, template_name, template_digest)
			VALUES ('m-a', 'sha256:2', '{}', 't', 'u', ?, ?, ?)`, origin, name, digest)
		return err
	}
	for _, tc := range []struct {
		origin, name, digest string
		ok                   bool
	}{
		{"template", "voice", "sha256:abc", true},
		{"edit", "", "", true},
		{"unknown", "", "", true},
		{"template", "", "", false},
		{"template", "voice", "", false},
		{"edit", "voice", "sha256:abc", false},
		{"edit", "", "sha256:abc", false},
		{"unknown", "voice", "sha256:abc", false},
		{"other", "", "", false},
	} {
		if err := insert(tc.origin, tc.name, tc.digest); (err == nil) != tc.ok {
			t.Errorf("origin %q template %q digest %q: err = %v, want ok %v", tc.origin, tc.name, tc.digest, err, tc.ok)
		}
	}
}

// TestRemovalMigration: existing agents and mandates are not removed; a removed one
// stays revoked; audit entries are found by the mandate they name.
func TestRemovalMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 14)); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO agents (client_id, display_name, status, created_at, created_by) VALUES ('hm-client:a', 'A', 'revoked', 't', 'u')`,
		`INSERT INTO agents (client_id, display_name, status, created_at, created_by) VALUES ('hm-client:b', 'B', 'active', 't', 'u')`,
		`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
			VALUES ('m-a', 'hm-client:a', 'revoked', 'sha256:1', 60, 't1', 't2')`,
		`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at)
			VALUES ('m-b', 'hm-client:b', 'active', 'sha256:2', 60, 't1', 't2')`,
		`INSERT INTO audit_log (seq, recorded_at, event, entry, digest)
			VALUES (1, 't', 'mandate.revoked', '{"mandate":{"id":"m-a","digest":"sha256:1"}}', 'sha256:e')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	var removed int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM agents WHERE removed_at IS NOT NULL OR purged_at IS NOT NULL OR removed_by <> '')
		+ (SELECT count(*) FROM mandates WHERE removed_at IS NOT NULL OR purged_at IS NOT NULL OR removed_by <> '')`).Scan(&removed); err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Errorf("%d rows removed by the migration", removed)
	}
	var seq int
	if err := db.QueryRow(`SELECT seq FROM audit_log WHERE mandate_id = 'm-a'`).Scan(&seq); err != nil || seq != 1 {
		t.Errorf("entry by mandate: seq %d, %v", seq, err)
	}
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{`UPDATE agents SET removed_at = 't' WHERE client_id = 'hm-client:a'`, true},
		{`UPDATE agents SET removed_at = 't' WHERE client_id = 'hm-client:b'`, false},
		{`UPDATE agents SET status = 'active' WHERE client_id = 'hm-client:a'`, false},
		{`UPDATE mandates SET removed_at = 't' WHERE id = 'm-a'`, true},
		{`UPDATE mandates SET removed_at = 't' WHERE id = 'm-b'`, false},
		{`UPDATE mandates SET status = 'active' WHERE id = 'm-a'`, false},
		// Inserted already removed: only revoked.
		{`INSERT INTO agents (client_id, display_name, status, created_at, created_by, removed_at) VALUES ('hm-client:c', 'C', 'active', 't', 'u', 't')`, false},
		{`INSERT INTO agents (client_id, display_name, status, created_at, created_by, removed_at) VALUES ('hm-client:d', 'D', 'revoked', 't', 'u', 't')`, true},
		{`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at, removed_at)
			VALUES ('m-c', 'hm-client:a', 'active', 'sha256:3', 60, 't1', 't2', 't')`, false},
		{`INSERT INTO mandates (id, client_id, status, current_digest, max_actions_per_hour, created_at, updated_at, removed_at)
			VALUES ('m-d', 'hm-client:d', 'revoked', 'sha256:4', 60, 't1', 't2', 't')`, true},
		// A removal and a purge are never undone.
		{`UPDATE agents SET removed_at = NULL WHERE client_id = 'hm-client:a'`, false},
		{`UPDATE mandates SET removed_at = NULL WHERE id = 'm-a'`, false},
		{`UPDATE agents SET purged_at = 't' WHERE client_id = 'hm-client:a'`, true},
		{`UPDATE mandates SET purged_at = 't' WHERE id = 'm-a'`, true},
		{`UPDATE agents SET purged_at = NULL WHERE client_id = 'hm-client:a'`, false},
		{`UPDATE mandates SET purged_at = NULL WHERE id = 'm-a'`, false},
		{`UPDATE agents SET removed_at = 't2', purged_at = 't2' WHERE client_id = 'hm-client:a'`, true},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
}

// releasedMigrations are the checksums of migrations that installations have applied.
// An applied migration must never change, not even in a comment: Migrate refuses to
// start with ErrMigrationChanged. Add every new migration here once it is installed
// anywhere; change nothing else.
var releasedMigrations = map[string]string{
	"0001_settings.sql":               "0297d128ce4f2b60f8e480e78da3f162672cfe0dc2d24c51420fcfc64f5ba100",
	"0002_audit_log.sql":              "ab6c29a63ab53fe583b65fc09ab54b56a3ddc2fedcd5c53b25c6256ac8adad10",
	"0003_agents.sql":                 "307b8e72b77c6d62c528f697a2f076ac99a35c9995116a89cfa7e509587ccec1",
	"0004_mandates.sql":               "c04cf59857fac44043918653bbd8ef50120b394723cd7d733b205e2244b1cfd8",
	"0005_oauth_tokens.sql":           "3b6ec7a20b6279d6dfa31fd32233f40bbc793a3d5f56a993683624be5e24079d",
	"0006_admission.sql":              "0758cf5f9d4e93d53220a8b05e952b03c8d652359cc4f4549f15d41cda56e387",
	"0007_approvers.sql":              "1a04af8976eeaf780036e4e90cc4fe68c89fb1b6ee0e07a02350f70a1090707f",
	"0008_approver_channels.sql":      "d094c2ec7ed9a395c3d9b0bacc637ea365614ca647bde1fc1f00337d929a999a",
	"0009_ui.sql":                     "1dd679e9b9c12c6b2f1c416a29bafb58cd352b8f27af29f05720fbacec395a18",
	"0010_critical_entities.sql":      "fca46aa8393927162c32b211044d0acb6a0fafdb5f973196c5dec76f352da5bd",
	"0011_mandate_versions.sql":       "6d154348cd038ede10fff7017712bf031e4873a6d91d44504c60051be191ed87",
	"0012_entity_renames.sql":         "aae965a7b15e1eaa9524b4da25db1dcff697eed8e0df8a4bb09478af4b7cc7ec",
	"0013_audit_directory.sql":        "f2dbbab4ba6ac677b45b72b5aaaf6239162ef8c2cab41700959278547c5d06d2",
	"0014_mandate_version_origin.sql": "74ef985cbb3a5f900c04ecdc8cac36c822d5069044055ebc8250fd0132b8d7b7",
	"0015_removal.sql":                "9244ae0d94900ef483696837d304167ce0b989024e112cc86a7a996b9a495b44",
	"0016_approval_journal.sql":       "7ea14b40c83a5ef5d7024ecf52f773be6ca5c4d12360af83b8d50f0849f1eeda",
	"0017_approval_agent_ref.sql":     "ef535ca0ef741595ffe3d8106ec82a5283ede1c9911b4330ebacc0c7c0bb1954",
	"0018_approval_dedup.sql":         "7a011b6d3563d79826b61128a20eacb198978ecae041d1539c604e784e941d19",
	"0019_area_sets.sql":              "cabf57a3787ac85599c94340c0f120fe662d5a87c55a2738d18fbe3c9cd63ea8",
	"0020_audit_mode.sql":             "28151e29cd8b90605768033cd510b99b1c93c29b303d9b54a155e2a70a438690",
	"0021_execution_intents.sql":      "e0e9a2d3f1993452804ec7374a7490ce308f530512d46a34400d98e473b89b05",
	"0022_dpop_binding.sql":           "5e6055a4e828355c95499f6f8727703535b6bb3b0d61f272b0f15d506b80ba15",
	"0023_ct_watch.sql":               "ab7c9bb70d7cd6222593b18f6576dbd86a97e1976de7087358b2287b28cdbc5c",
}

func TestReleasedMigrationsAreFrozen(t *testing.T) {
	for name, want := range releasedMigrations {
		data, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			t.Errorf("%s: %v (a released migration must never be removed or renamed)", name, err)
			continue
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s changed (sha256 %s, released %s): installations refuse to start; restore it byte for byte", name, got, want)
		}
	}
}

// Migration 0016: an approval request enters the journal open and only moves forward, so
// that no row can be turned back into one that is waiting or executing.
func TestApprovalJournalOnlyMovesForward(t *testing.T) {
	db := openRaw(t)
	if err := migrate(context.Background(), db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	insert := func(id, state string) string {
		return `INSERT INTO approval_journal (id, client_id, entity_id, action, params_digest, created_at, expires_at, state, tag, notified, decision, ended_at)
			VALUES ('` + id + `', 'hm-client:a', 'lock.front_door', 'unlock', 'sha256:1', 't', 't', '` + state + `', 'hm_x', '[]', '{}', NULL)`
	}
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{insert(a, "open"), true},
		{insert(b, "executing"), false},
		{insert(strings.Repeat("c", 31), "open"), false},
		{`UPDATE approval_journal SET state = 'ended' WHERE id = '` + a + `'`, false}, // without ended_at
		{`UPDATE approval_journal SET state = 'executing' WHERE id = '` + a + `'`, true},
		{`UPDATE approval_journal SET state = 'open' WHERE id = '` + a + `'`, false},
		{`UPDATE approval_journal SET notice = 'other' WHERE id = '` + a + `'`, false},
		{`UPDATE approval_journal SET state = 'ended', ended_at = 't' WHERE id = '` + a + `'`, true},
		{`UPDATE approval_journal SET state = 'executing', ended_at = NULL WHERE id = '` + a + `'`, false},
		{`UPDATE approval_journal SET state = 'open', ended_at = NULL WHERE id = '` + a + `'`, false},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
}

// Migration 0025 adds the idempotency keys of direct actions to a database of 0024 (an
// update from 0.1.5) without touching what is there; a key is running without an end and
// ended with one, and one per agent.
func TestDirectKeysMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 24)); err != nil {
		t.Fatal(err)
	}
	if tableExists(t, db, "direct_keys") {
		t.Fatal("direct_keys before 0025")
	}
	if _, err := db.Exec(`INSERT INTO execution_intents (id, created_at, decision) VALUES ('` + strings.Repeat("a", 32) + `', 't', '{}')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	var intents int
	if err := db.QueryRow(`SELECT count(*) FROM execution_intents`).Scan(&intents); err != nil || intents != 1 {
		t.Errorf("intents after the migration = %d, %v", intents, err)
	}
	insert := func(client, key, status, ended string) string {
		return `INSERT INTO direct_keys (client_id, idempotency_key, entity_id, params_digest, status, created_at, ended_at)
			VALUES ('` + client + `', '` + key + `', 'light.kitchen', 'sha256:1', '` + status + `', 't', ` + ended + `)`
	}
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{insert("hm-client:a", "lights-0001", "running", "NULL"), true},
		{insert("hm-client:a", "lights-0001", "running", "NULL"), false}, // one per agent and key
		{insert("hm-client:b", "lights-0001", "executed", "'t'"), true},
		{insert("hm-client:a", "lights-0002", "running", "'t'"), false},
		{insert("hm-client:a", "lights-0003", "failed", "NULL"), false},
		{insert("hm-client:a", "lights-0004", "other", "'t'"), false},
		{insert("hm-client:a", "short", "denied", "'t'"), false},
		{insert("hm-client:a", strings.Repeat("k", 65), "denied", "'t'"), false},
		{insert("hm-client:a", "lights-0005", "unavailable", "'t'"), true},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
}

// Migration 0026 turns the approvers' devices into channels of an adapter (gateway step 5b):
// every phone of a database of 0025 (an update from 0.1.6) becomes a push channel of the
// Home Assistant adapter with its notify service as address and its switch for critical
// requests unchanged. A device is one per person, adapter, kind and address, the critical
// switch and the cascade with its approver stay, and no part of a channel may be empty.
func TestApproverDeviceChannelsMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 25)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approvers (user_id, language, ui, ui_critical, created_at) VALUES
		('u1', 'de', 1, 1, '2026-10-01T00:00:00Z'), ('u2', '', 0, 0, '2026-10-02T00:00:00Z'), ('u3', 'en', 1, 0, '2026-10-03T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approver_devices (user_id, notify_service, critical) VALUES
		('u1', 'mobile_app_iphone', 1), ('u1', 'mobile_app_mac', 0), ('u2', 'mobile_app_pixel_9', 0), ('u2', 'mobile_app_iphone', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	devices := func() []string {
		t.Helper()
		rows, err := db.Query(`SELECT user_id, adapter, kind, address, critical FROM approver_devices ORDER BY user_id, address, adapter, kind`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var user, adapter, kind, address string
			var critical int
			if err := rows.Scan(&user, &adapter, &kind, &address, &critical); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s %s/%s/%s critical=%d", user, adapter, kind, address, critical))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := []string{
		"u1 hass/push/mobile_app_iphone critical=1", "u1 hass/push/mobile_app_mac critical=0",
		"u2 hass/push/mobile_app_iphone critical=1", "u2 hass/push/mobile_app_pixel_9 critical=0",
	}
	if got := devices(); !slices.Equal(got, want) {
		t.Fatalf("devices after the migration %q, want %q", got, want)
	}
	var approvers string
	if err := db.QueryRow(`SELECT group_concat(user_id || ' ' || language || ' ' || ui || ui_critical || ' ' || created_at, ';')
		FROM (SELECT * FROM approvers ORDER BY user_id)`).Scan(&approvers); err != nil {
		t.Fatal(err)
	}
	if want := "u1 de 11 2026-10-01T00:00:00Z;u2  00 2026-10-02T00:00:00Z;u3 en 10 2026-10-03T00:00:00Z"; approvers != want {
		t.Errorf("approvers after the migration %q, want %q", approvers, want)
	}
	if tableExists(t, db, "approver_devices_new") {
		t.Error("the table of the rebuild is left over")
	}
	insert := func(user, adapter, kind, address, critical string) string {
		return `INSERT INTO approver_devices (user_id, adapter, kind, address, critical) VALUES ('` + user + `', '` + adapter + `', '` + kind + `', '` + address + `', ` + critical + `)`
	}
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{insert("u1", "hass", "push", "mobile_app_iphone", "1"), false}, // the same device twice
		{insert("u1", "other", "push", "mobile_app_iphone", "1"), true}, // the same address of another adapter
		{insert("u1", "hass", "mail", "mobile_app_iphone", "1"), true},  // or of another kind
		{insert("u3", "hass", "push", "mobile_app_iphone", "0"), true},  // another person's device
		{insert("u1", "hass", "push", "mobile_app_tablet", "2"), false}, // critical is a switch
		{insert("u1", "", "push", "mobile_app_tablet", "1"), false},
		{insert("u1", "hass", "", "mobile_app_tablet", "1"), false},
		{insert("u1", "hass", "push", "", "1"), false},
		{insert("nobody", "hass", "push", "mobile_app_tablet", "1"), false}, // no such approver
		{`INSERT INTO approver_devices (user_id, address) VALUES ('u3', 'mobile_app_tablet')`, true},
		{`INSERT INTO approver_devices (user_id, notify_service) VALUES ('u3', 'mobile_app_old')`, false},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
	// Defaults: a device without adapter and kind is a phone of Home Assistant, with
	// critical requests.
	var adapter, kind string
	var critical int
	if err := db.QueryRow(`SELECT adapter, kind, critical FROM approver_devices WHERE address = 'mobile_app_tablet'`).Scan(&adapter, &kind, &critical); err != nil ||
		adapter != "hass" || kind != "push" || critical != 1 {
		t.Errorf("defaults %s/%s critical=%d, %v", adapter, kind, critical, err)
	}
	if _, err := db.Exec(`DELETE FROM approvers WHERE user_id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM approver_devices WHERE user_id = 'u1'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("devices of a removed approver: %d, %v", n, err)
	}
	var fk int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Errorf("foreign key check: %d, %v", fk, err)
	}
}

// Migration 0027 stores the persons (gateway step 6b, S6-F3): every approver of a database
// of 0026 becomes a person with the same ID and a login of Home Assistant's adapter whose
// subject is that ID, confirmed by the migration. The approvers and their devices stay as
// they were; an approver needs a person, a login exists once per source and subject, and
// removing a person removes their logins, their approver entry and its devices.
func TestPersonsMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 26)); err != nil {
		t.Fatal(err)
	}
	if tableExists(t, db, "persons") || tableExists(t, db, "person_logins") {
		t.Fatal("persons before 0027")
	}
	if _, err := db.Exec(`INSERT INTO approvers (user_id, language, ui, ui_critical, created_at) VALUES
		('u1', 'de', 1, 1, '2026-10-01T00:00:00Z'), ('u2', '', 0, 0, '2026-10-02T00:00:00Z'), ('u3', 'en', 1, 0, '2026-10-03T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approver_devices (user_id, adapter, kind, address, critical) VALUES
		('u1', 'hass', 'push', 'mobile_app_iphone', 1), ('u1', 'hass', 'push', 'mobile_app_mac', 0),
		('u2', 'hass', 'push', 'mobile_app_pixel_9', 0), ('u2', 'other', 'push', 'anna@example', 1)`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		var approvers, devices sql.NullString
		if err := db.QueryRow(`SELECT group_concat(user_id || ' ' || language || ' ' || ui || ui_critical || ' ' || created_at, ';')
			FROM (SELECT * FROM approvers ORDER BY user_id)`).Scan(&approvers); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT group_concat(user_id || ' ' || adapter || '/' || kind || '/' || address || ' ' || critical, ';')
			FROM (SELECT * FROM approver_devices ORDER BY user_id, address, adapter, kind)`).Scan(&devices); err != nil {
			t.Fatal(err)
		}
		return approvers.String + "|" + devices.String
	}
	before := snapshot()
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Errorf("approvers and devices after the migration\n%s\nwant\n%s", after, before)
	}
	var persons, logins string
	if err := db.QueryRow(`SELECT group_concat(id || ' ' || created_at, ';') FROM (SELECT * FROM persons ORDER BY id)`).Scan(&persons); err != nil {
		t.Fatal(err)
	}
	if want := "u1 2026-10-01T00:00:00Z;u2 2026-10-02T00:00:00Z;u3 2026-10-03T00:00:00Z"; persons != want {
		t.Errorf("persons %q, want %q", persons, want)
	}
	if err := db.QueryRow(`SELECT group_concat(person_id || ' ' || source || '/' || subject || ' ' || since || ' ' || confirmed, ';')
		FROM (SELECT * FROM person_logins ORDER BY person_id)`).Scan(&logins); err != nil {
		t.Fatal(err)
	}
	if want := "u1 hass/u1 2026-10-01T00:00:00Z migration;u2 hass/u2 2026-10-02T00:00:00Z migration;u3 hass/u3 2026-10-03T00:00:00Z migration"; logins != want {
		t.Errorf("logins %q, want %q", logins, want)
	}
	for _, leftover := range []string{"approvers_new", "approver_devices_new"} {
		if tableExists(t, db, leftover) {
			t.Errorf("the table %s of the rebuild is left over", leftover)
		}
	}
	var schema string
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name = 'approver_devices'`).Scan(&schema); err != nil ||
		strings.Contains(schema, "approvers_new") || !strings.Contains(schema, `"approvers"`) {
		t.Errorf("approver_devices refers elsewhere: %s, %v", schema, err)
	}
	login := func(person, source, subject, confirmed string) string {
		return `INSERT INTO person_logins (person_id, source, subject, since, confirmed) VALUES ('` + person + `', '` + source + `', '` + subject + `', 't', '` + confirmed + `')`
	}
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{`INSERT INTO approvers (user_id, created_at) VALUES ('nobody', 't')`, false}, // an approver is a person
		{`INSERT INTO persons (id, created_at) VALUES ('u4', 't')`, true},
		{`INSERT INTO persons (id, created_at) VALUES ('u4', 't')`, false},
		{`INSERT INTO persons (id, created_at) VALUES ('', 't')`, false},
		{`INSERT INTO approvers (user_id, created_at) VALUES ('u4', 't')`, true},
		{login("u4", "hass", "u1", "sign_in"), false}, // a login exists once, it never moves
		{login("u1", "hass", "u1", "sign_in"), false},
		{login("u4", "other", "u1", "sign_in"), true}, // the same subject of another source
		{login("u1", "other", "anna", "sign_in"), true},
		{login("u1", "third", "anna", "sign_in"), true}, // a person may have several logins
		{login("nobody", "hass", "x1", "sign_in"), false},
		{login("u4", "", "x2", "sign_in"), false},
		{login("u4", "hass", "", "sign_in"), false},
		{login("u4", "hass", "x3", ""), false},
		{`INSERT INTO person_logins (person_id, source, subject, since) VALUES ('u4', 'hass', 'x4', 't')`, false},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
	count := func(query string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Removing an approver keeps the person; removing a person removes everything of theirs.
	if _, err := db.Exec(`DELETE FROM approvers WHERE user_id = 'u2'`); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM approver_devices WHERE user_id = 'u2'`); n != 0 {
		t.Errorf("devices of a removed approver: %d", n)
	}
	if n := count(`SELECT count(*) FROM persons WHERE id = 'u2'`) + count(`SELECT count(*) FROM person_logins WHERE person_id = 'u2'`); n != 2 {
		t.Errorf("person and login of a removed approver: %d, want 2", n)
	}
	if _, err := db.Exec(`DELETE FROM persons WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT count(*) FROM approvers WHERE user_id = 'u1'`, `SELECT count(*) FROM approver_devices WHERE user_id = 'u1'`,
		`SELECT count(*) FROM person_logins WHERE person_id = 'u1'`} {
		if n := count(q); n != 0 {
			t.Errorf("%s after removing the person = %d", q, n)
		}
	}
	if n := count(`SELECT count(*) FROM approvers`); n != 2 {
		t.Errorf("approvers left %d, want u3 and u4", n)
	}
	if n := count(`SELECT count(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Errorf("foreign key check: %d", n)
	}
}

// Migration 0028 gives each approver's device the adapter's binding of its device (#297):
// a nullable column, empty for every device of a database of 0027 (the gateway binds them
// on their first read). The devices stay as they were, an empty binding is refused, and
// the cascade with the person stays.
func TestApproverDeviceBindingMigration(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t)
	if err := migrate(ctx, db, upTo(t, 27)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO persons (id, created_at) VALUES ('u1', 't'), ('u2', 't')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approvers (user_id, language, ui, ui_critical, created_at) VALUES ('u1', 'de', 1, 1, 't'), ('u2', '', 0, 0, 't')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO approver_devices (user_id, adapter, kind, address, critical) VALUES
		('u1', 'hass', 'push', 'mobile_app_iphone', 1), ('u1', 'hass', 'push', 'mobile_app_mac', 0), ('u2', 'other', 'push', 'anna@example', 1)`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		var s sql.NullString
		if err := db.QueryRow(`SELECT group_concat(user_id || ' ' || adapter || '/' || kind || '/' || address || ' ' || critical, ';')
			FROM (SELECT * FROM approver_devices ORDER BY user_id, address)`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s.String
	}
	before := snapshot()
	if err := migrate(ctx, db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Errorf("devices after the migration\n%s\nwant\n%s", after, before)
	}
	var unbound int
	if err := db.QueryRow(`SELECT count(*) FROM approver_devices WHERE binding IS NULL AND needs_choice = 0`).Scan(&unbound); err != nil || unbound != 3 {
		t.Errorf("unbound devices %d, %v", unbound, err)
	}
	for _, tc := range []struct {
		stmt string
		ok   bool
	}{
		{`UPDATE approver_devices SET binding = '0f1e2d3c4b5a69788796a5b4c3d2e1f0' WHERE address = 'mobile_app_iphone'`, true},
		{`UPDATE approver_devices SET binding = '' WHERE address = 'mobile_app_mac'`, false},
		{`UPDATE approver_devices SET binding = x'07' WHERE address = 'mobile_app_mac'`, false}, // STRICT: text only
		{`INSERT INTO approver_devices (user_id, adapter, kind, address, critical, binding) VALUES ('u2', 'hass', 'push', 'mobile_app_iphone', 1, 'dev-1')`, true},
		{`INSERT INTO approver_devices (user_id, adapter, kind, address, critical, binding) VALUES ('u2', 'hass', 'push', 'mobile_app_iphone', 1, 'dev-2')`, false},
		// A device without a binding may wait for an administrator's choice; a bound one not.
		{`UPDATE approver_devices SET needs_choice = 1 WHERE address = 'mobile_app_mac'`, true},
		{`UPDATE approver_devices SET needs_choice = 1 WHERE address = 'mobile_app_iphone'`, false},
		{`UPDATE approver_devices SET needs_choice = 2 WHERE address = 'mobile_app_mac'`, false},
		{`UPDATE approver_devices SET binding = 'dev-3' WHERE address = 'mobile_app_mac'`, false},
		{`UPDATE approver_devices SET binding = 'dev-3', needs_choice = 0 WHERE address = 'mobile_app_mac'`, true},
	} {
		if _, err := db.Exec(tc.stmt); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.stmt, err, tc.ok)
		}
	}
	if _, err := db.Exec(`DELETE FROM persons WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM approver_devices WHERE user_id = 'u1'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("devices of a removed person %d, %v", left, err)
	}
	var fk int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Errorf("foreign key check: %d, %v", fk, err)
	}
}
