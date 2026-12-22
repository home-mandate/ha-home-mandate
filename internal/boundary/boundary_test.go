// SPDX-License-Identifier: AGPL-3.0-or-later

package boundary

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const mod = "example.org/m"

// rules are the rules of this repository, applied to a small tree.
func rules(allowed ...string) Rules {
	return Rules{
		Module:       mod,
		Adapter:      "internal/hass",
		AdapterUsers: []string{"cmd", "e2e", "tools"},
		Leaf:         "platform",
		Allowed:      allowed,
	}
}

// tree writes files (slash path => Go source) below a new directory and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// src is a Go file of package pkg that imports paths.
func src(pkg string, paths ...string) string {
	var b strings.Builder
	b.WriteString("package " + pkg + "\n\n")
	for _, p := range paths {
		b.WriteString("import _ \"" + p + "\"\n")
	}
	return b.String()
}

// check runs Check and returns the violations as "rule file import".
func check(t *testing.T, root string, r Rules) []string {
	t.Helper()
	found, err := Check(root, r)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	out := make([]string, 0, len(found))
	for _, v := range found {
		out = append(out, v.Rule+" "+v.File+" "+v.Import)
	}
	return out
}

func TestCheckAcceptsTheIntendedLayout(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/hass/client.go":      src("hass", "context", mod+"/platform"),
		"internal/hass/client_test.go": src("hass", "testing", mod+"/internal/hass/sub"),
		"internal/hass/sub/sub.go":     src("sub", mod+"/internal/hass"),
		"platform/doc.go":              src("platform", "time"),
		"platform/fake/fake.go":        src("fake", "context", mod+"/platform"),
		"cmd/home-mandate/serve.go":    src("main", mod+"/internal/hass", mod+"/internal/core"),
		"e2e/env_test.go":              src("e2e", mod+"/internal/hass"),
		"tools/x/main.go":              src("main", mod+"/internal/hass"),
		"internal/core/core.go":        src("core", mod+"/platform", "github.com/other/lib"),
		"internal/core/old.go":         src("core", mod+"/internal/hass"),
		"internal/core/old_test.go":    src("core", mod+"/internal/hass/sub"),
	})
	if got := check(t, root, rules("internal/core/old.go", "internal/core/old_test.go")); len(got) != 0 {
		t.Fatalf("violations in the intended layout: %q", got)
	}
}

func TestCheckFindsEachViolation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		allowed []string
		want    []string
	}{
		{
			name:  "R1 the core imports the adapter",
			files: map[string]string{"internal/core/a.go": src("core", "fmt", mod+"/internal/hass")},
			want:  []string{"R1 internal/core/a.go " + mod + "/internal/hass"},
		},
		{
			name:  "R1 a test file counts as well",
			files: map[string]string{"internal/core/a_test.go": src("core", mod+"/internal/hass")},
			want:  []string{"R1 internal/core/a_test.go " + mod + "/internal/hass"},
		},
		{
			name:  "R1 a package below the adapter is the adapter",
			files: map[string]string{"internal/core/a.go": src("core", mod+"/internal/hass/sub")},
			want:  []string{"R1 internal/core/a.go " + mod + "/internal/hass/sub"},
		},
		{
			name:  "R1 a directory that only starts like an allowed one",
			files: map[string]string{"cmdx/a.go": src("cmdx", mod+"/internal/hass"), "e2ework/a.go": src("x", mod+"/internal/hass")},
			want:  []string{"R1 cmdx/a.go " + mod + "/internal/hass", "R1 e2ework/a.go " + mod + "/internal/hass"},
		},
		{
			name:  "R1 a package that only starts like the adapter is not the adapter",
			files: map[string]string{"internal/hassle/a.go": src("hassle", mod+"/internal/hass")},
			want:  []string{"R1 internal/hassle/a.go " + mod + "/internal/hass"},
		},
		{
			name:    "R2 a listed file no longer imports the adapter",
			files:   map[string]string{"internal/core/a.go": src("core", "fmt")},
			allowed: []string{"internal/core/a.go"},
			want:    []string{"R2 internal/core/a.go "},
		},
		{
			name:    "R2 a listed file is gone",
			files:   map[string]string{"internal/core/a.go": src("core")},
			allowed: []string{"internal/core/gone.go"},
			want:    []string{"R2 internal/core/gone.go "},
		},
		{
			name:    "R2 a listed file the rules allow anyway",
			files:   map[string]string{"cmd/a.go": src("main", mod+"/internal/hass")},
			allowed: []string{"cmd/a.go"},
			want:    []string{"R2 cmd/a.go "},
		},
		{
			name:  "R3 the platform package imports the adapter",
			files: map[string]string{"platform/a.go": src("platform", mod+"/internal/hass")},
			want:  []string{"R3 platform/a.go " + mod + "/internal/hass"},
		},
		{
			name:  "R3 the platform package imports the core",
			files: map[string]string{"platform/a.go": src("platform", "time", mod+"/internal/core")},
			want:  []string{"R3 platform/a.go " + mod + "/internal/core"},
		},
		{
			name:  "R3 a package below platform imports a foreign module",
			files: map[string]string{"platform/fake/a_test.go": src("fake", "github.com/other/lib")},
			want:  []string{"R3 platform/fake/a_test.go github.com/other/lib"},
		},
		{
			name:  "R3 a package that only starts like platform is not platform",
			files: map[string]string{"platform/a.go": src("platform", mod+"/platformx")},
			want:  []string{"R3 platform/a.go " + mod + "/platformx"},
		},
		{
			name:  "R4 the adapter imports the core",
			files: map[string]string{"internal/hass/a.go": src("hass", "context", mod+"/internal/core")},
			want:  []string{"R4 internal/hass/a.go " + mod + "/internal/core"},
		},
		{
			name:  "R4 a package that only starts like the adapter is core",
			files: map[string]string{"internal/hass/a.go": src("hass", mod+"/internal/hassle")},
			want:  []string{"R4 internal/hass/a.go " + mod + "/internal/hassle"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := check(t, tree(t, tc.files), rules(tc.allowed...))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("violations\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestCheckSkipsWhatIsNotBuilt(t *testing.T) {
	bad := src("x", mod+"/internal/hass")
	root := tree(t, map[string]string{
		"internal/core/testdata/a.go":  bad,
		"web/node_modules/lib/a.go":    bad,
		".git/a.go":                    bad,
		"internal/core/_old/a.go":      bad,
		"internal/core/README.md":      "import \"" + mod + "/internal/hass\"",
		"internal/core/a.go":           src("core"),
		"internal/core/testdatax/b.go": bad,
	})
	want := []string{"R1 internal/core/testdatax/b.go " + mod + "/internal/hass"}
	if got := check(t, root, rules()); !slices.Equal(got, want) {
		t.Fatalf("violations\n got %q\nwant %q", got, want)
	}
}

func TestCheckReadsEveryBuildTag(t *testing.T) {
	root := tree(t, map[string]string{
		"internal/core/a_linux.go": "//go:build linux\n\n" + src("core", mod+"/internal/hass"),
		"internal/core/b.go":       "//go:build ignore\n\n" + src("core", mod+"/internal/hass"),
	})
	want := []string{
		"R1 internal/core/a_linux.go " + mod + "/internal/hass",
		"R1 internal/core/b.go " + mod + "/internal/hass",
	}
	if got := check(t, root, rules()); !slices.Equal(got, want) {
		t.Fatalf("violations\n got %q\nwant %q", got, want)
	}
}

func TestCheckFailsOnAFileItCannotRead(t *testing.T) {
	root := tree(t, map[string]string{"internal/core/a.go": "package core\n\nimport (\n"})
	if _, err := Check(root, rules()); err == nil || !strings.Contains(err.Error(), "internal/core/a.go") {
		t.Fatalf("Check of a broken file: err = %v, want one that names the file", err)
	}
	if _, err := Check(filepath.Join(root, "missing"), rules()); err == nil {
		t.Fatal("Check of a missing directory: no error")
	}
}

func TestCheckRefusesIncompleteRules(t *testing.T) {
	root := tree(t, map[string]string{"a.go": src("a")})
	for name, r := range map[string]Rules{
		"no module":  {Adapter: "internal/hass", Leaf: "platform"},
		"no adapter": {Module: mod, Leaf: "platform"},
		"no leaf":    {Module: mod, Adapter: "internal/hass"},
	} {
		if _, err := Check(root, r); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestViolationSaysWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		v    Violation
		want string
	}{
		{Violation{Rule: "R1", File: "internal/a/a.go", Import: "m/internal/hass"}, "internal/a/a.go imports m/internal/hass"},
		{Violation{Rule: "R2", File: "internal/a/a.go"}, "remove internal/a/a.go from the list"},
		{Violation{Rule: "R3", File: "platform/a.go", Import: "m/internal/a"}, "platform/a.go imports m/internal/a"},
		{Violation{Rule: "R4", File: "internal/hass/a.go", Import: "m/internal/a"}, "internal/hass/a.go imports m/internal/a"},
	} {
		got := tc.v.String()
		if !strings.HasPrefix(got, tc.v.Rule+": ") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q in it", tc.v.Rule, got, tc.want)
		}
	}
}
