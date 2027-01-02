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
func rules() Rules {
	return Rules{
		Module:       mod,
		Adapter:      "internal/hass",
		AdapterUsers: []string{"cmd", "e2e", "tools"},
		Leaf:         "platform",
		Gateway:      "server",
		Wiring:       []string{"cmd/home-mandate", "internal/hassconfig"},
		CoreOnly:     []string{"e2e/core", "tools/fakegateway"},
		TestOnly:     []string{"platform/adaptertest"},
	}
}

// tree writes files (slash path => Go source) below a new directory and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"internal/hass", "internal/hassconfig", "platform", "server", "cmd/home-mandate", "e2e/core", "tools/fakegateway", "platform/adaptertest"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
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
		"internal/hass/client.go":       src("hass", "context", mod+"/platform"),
		"internal/hass/client_test.go":  src("hass", "testing", mod+"/internal/hass/sub", mod+"/platform/fake", mod+"/server"),
		"internal/hass/sub/sub.go":      src("sub", mod+"/internal/hass"),
		"platform/doc.go":               src("platform", "time"),
		"platform/fake/fake.go":         src("fake", "context", mod+"/platform"),
		"cmd/home-mandate/main.go":      src("main", "os", mod+"/internal/hass", mod+"/internal/hassconfig", mod+"/server"),
		"cmd/home-mandate/a_test.go":    src("main", mod+"/platform/fake", mod+"/internal/hass"),
		"internal/hassconfig/a_test.go": src("hassconfig", mod+"/server", "github.com/other/lib"),
		"internal/hassconfig/a.go":      src("hassconfig", mod+"/internal/hass", mod+"/server", mod+"/platform"),
		"server/server.go":              src("server", mod+"/internal/core", mod+"/platform", "github.com/other/lib"),
		"e2e/env_test.go":               src("e2e", mod+"/internal/hass"),
		"tools/x/main.go":               src("main", mod+"/internal/hass"),
		"e2e/core/env_test.go":          src("core", mod+"/internal/core", mod+"/tools/fakegateway/sub", "github.com/other/lib"),
		"tools/fakegateway/main.go":     src("main", mod+"/platform/fake/house", mod+"/server"),
		"platform/fake/house/house.go":  src("house", "net/http", mod+"/platform", mod+"/platform/fake"),
		"internal/core/core.go":         src("core", mod+"/platform", "github.com/other/lib"),
		"internal/core/core_test.go":    src("core", mod+"/platform/fake", mod+"/server"),
		"platform/adaptertest/a.go":     src("adaptertest", "testing", mod+"/platform", mod+"/platform/adaptertest/sub"),
		"internal/hass/house_test.go":   src("hass", mod+"/platform/adaptertest"),
	})
	if got := check(t, root, rules()); len(got) != 0 {
		t.Fatalf("violations in the intended layout: %q", got)
	}
}

func TestCheckFindsEachViolation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name: "R7 the tests and tools of the core import the adapter or what may import it",
			files: map[string]string{"e2e/core/a_test.go": src("core", mod+"/internal/hass", mod+"/e2e"),
				"tools/fakegateway/a.go": src("main", mod+"/cmd/home-mandate", mod+"/internal/hassconfig", mod+"/tools/x")},
			want: []string{"R7 e2e/core/a_test.go " + mod + "/internal/hass", "R7 e2e/core/a_test.go " + mod + "/e2e",
				"R7 tools/fakegateway/a.go " + mod + "/cmd/home-mandate", "R7 tools/fakegateway/a.go " + mod + "/internal/hassconfig",
				"R7 tools/fakegateway/a.go " + mod + "/tools/x"},
		},
		{
			name: "R8 a file that is no test imports a package for tests",
			files: map[string]string{"internal/hass/a.go": src("hass", mod+"/platform/adaptertest"), "platform/fake/a.go": src("fake", mod+"/platform/adaptertest/sub"),
				"platform/fake/a_test.go": src("fake", mod+"/platform/adaptertest"), "tools/x/main.go": src("main", mod+"/platform/adaptertest", mod+"/platform/adaptertestx")},
			want: []string{"R8 internal/hass/a.go " + mod + "/platform/adaptertest", "R8 platform/fake/a.go " + mod + "/platform/adaptertest/sub",
				"R8 tools/x/main.go " + mod + "/platform/adaptertest"},
		},
		{
			name:  "R3 the house of the tests imports the core",
			files: map[string]string{"platform/fake/house/a.go": src("house", mod+"/internal/core", "github.com/other/lib")},
			want:  []string{"R3 platform/fake/house/a.go " + mod + "/internal/core", "R3 platform/fake/house/a.go github.com/other/lib"},
		},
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
			name:  "R1 the gateway is the core, its tests too",
			files: map[string]string{"server/a.go": src("server", mod+"/internal/hass"), "server/a_test.go": src("server", mod+"/internal/hass")},
			want:  []string{"R1 server/a.go " + mod + "/internal/hass", "R1 server/a_test.go " + mod + "/internal/hass"},
		},
		{
			name:  "R1 the core imports the configuration of the adapter",
			files: map[string]string{"server/a_test.go": src("server", mod+"/internal/hassconfig"), "internal/core/a.go": src("core", mod+"/internal/hassconfig")},
			want:  []string{"R1 internal/core/a.go " + mod + "/internal/hassconfig", "R1 server/a_test.go " + mod + "/internal/hassconfig"},
		},
		{
			name:  "R1 the core imports what may import the adapter",
			files: map[string]string{"internal/core/a.go": src("core", mod+"/tools/x"), "server/a_test.go": src("server", mod+"/e2e")},
			want:  []string{"R1 internal/core/a.go " + mod + "/tools/x", "R1 server/a_test.go " + mod + "/e2e"},
		},
		{
			name: "R6 a package the go tool ignores in patterns, from anywhere",
			files: map[string]string{"internal/core/a.go": src("core", mod+"/internal/core/testdata/h"), "platform/a.go": src("platform", mod+"/platform/_x"),
				"tools/x/a.go": src("main", mod+"/tools/.y")},
			want: []string{"R6 internal/core/a.go " + mod + "/internal/core/testdata/h", "R6 platform/a.go " + mod + "/platform/_x", "R6 tools/x/a.go " + mod + "/tools/.y"},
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
		{
			name:  "R4 the adapter imports its configuration or the gateway",
			files: map[string]string{"internal/hass/a.go": src("hass", mod+"/internal/hassconfig", mod+"/server")},
			want:  []string{"R4 internal/hass/a.go " + mod + "/internal/hassconfig", "R4 internal/hass/a.go " + mod + "/server"},
		},
		{
			name: "R4 a test of the adapter may import the gateway, and nothing else of the core",
			files: map[string]string{"internal/hass/a_test.go": src("hass", mod+"/server", mod+"/server/sub", mod+"/internal/core"),
				"internal/hass/b_testx.go": src("hass", mod+"/server")},
			want: []string{"R4 internal/hass/a_test.go " + mod + "/server/sub", "R4 internal/hass/a_test.go " + mod + "/internal/core",
				"R4 internal/hass/b_testx.go " + mod + "/server"},
		},
		{
			name: "R5 a test file counts as well",
			files: map[string]string{"cmd/home-mandate/a_test.go": src("main", mod+"/internal/core", mod+"/server"),
				"internal/hassconfig/a_test.go": src("hassconfig", mod+"/internal/core")},
			want: []string{"R5 cmd/home-mandate/a_test.go " + mod + "/internal/core", "R5 internal/hassconfig/a_test.go " + mod + "/internal/core"},
		},
		{
			name: "R5 the program and the configuration import the core",
			files: map[string]string{"cmd/home-mandate/a.go": src("main", mod+"/internal/core"), "internal/hassconfig/a.go": src("hassconfig", mod+"/internal/core"),
				"internal/hassconfig/b.go": src("hassconfig", mod+"/server/sub", mod+"/serverx")},
			want: []string{"R5 cmd/home-mandate/a.go " + mod + "/internal/core", "R5 internal/hassconfig/a.go " + mod + "/internal/core",
				"R5 internal/hassconfig/b.go " + mod + "/server/sub", "R5 internal/hassconfig/b.go " + mod + "/serverx"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := check(t, tree(t, tc.files), rules())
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
		"vendor/example.org/lib/a.go":  bad,
		"internal/tool/go.mod":         "module example.org/tool\n",
		"internal/tool/a.go":           bad,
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

// A misspelled directory in the rules would make its rule check nothing; a root without Go
// files would make every rule check nothing.
func TestCheckRefusesRulesThatMatchNothing(t *testing.T) {
	root := tree(t, map[string]string{"internal/core/a.go": src("core")})
	for name, edit := range map[string]func(*Rules){
		"adapter missing":   func(r *Rules) { r.Adapter = "internal/has" },
		"leaf missing":      func(r *Rules) { r.Leaf = "platfrom" },
		"leaf is a file":    func(r *Rules) { r.Leaf = "internal/core/a.go" },
		"gateway missing":   func(r *Rules) { r.Gateway = "serverx" },
		"core only missing": func(r *Rules) { r.CoreOnly = append(r.CoreOnly, "e2e/cor") },
		"test only missing": func(r *Rules) { r.TestOnly = append(r.TestOnly, "platform/adaptertests") },
		"wiring missing":    func(r *Rules) { r.Wiring = append(r.Wiring, "internal/hasscfg") },
	} {
		r := rules()
		edit(&r)
		if _, err := Check(root, r); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := Check(root, rules()); err != nil {
		t.Errorf("the rules themselves: %v", err)
	}
	empty := tree(t, map[string]string{"README.md": "no Go here"})
	if _, err := Check(empty, rules()); err == nil || !strings.Contains(err.Error(), "no Go file") {
		t.Errorf("Check of a tree without Go files: err = %v", err)
	}
}

func TestModulePath(t *testing.T) {
	for name, tc := range map[string]struct{ mod, want string }{
		"plain":           {"module example.org/m\n\ngo 1.27\n", "example.org/m"},
		"quoted":          {"// comment\nmodule \"example.org/m\"\n", "example.org/m"},
		"with a comment":  {"module example.org/m // the gateway\n", "example.org/m"},
		"indented spaces": {"module   example.org/m  \n", "example.org/m"},
	} {
		root := tree(t, map[string]string{"go.mod": tc.mod})
		if got, err := ModulePath(root); err != nil || got != tc.want {
			t.Errorf("%s: ModulePath = %q, %v, want %q", name, got, err, tc.want)
		}
	}
	for name, content := range map[string]string{
		"no module line": "go 1.27\n",
		"empty path":     "module \n",
		"empty quotes":   "module \"\"\n",
		"bad quotes":     "module \"example.org/m\n",
	} {
		root := tree(t, map[string]string{"go.mod": content})
		if got, err := ModulePath(root); err == nil {
			t.Errorf("%s: ModulePath = %q, want an error", name, got)
		}
	}
	if _, err := ModulePath(t.TempDir()); err == nil {
		t.Error("ModulePath without go.mod: no error")
	}
}

func TestCheckRefusesIncompleteRules(t *testing.T) {
	root := tree(t, map[string]string{"a.go": src("a")})
	for name, edit := range map[string]func(*Rules){
		"no module":  func(r *Rules) { r.Module = "" },
		"no adapter": func(r *Rules) { r.Adapter = "" },
		"no leaf":    func(r *Rules) { r.Leaf = "" },
		"no gateway": func(r *Rules) { r.Gateway = "" },
		"no wiring":  func(r *Rules) { r.Wiring = nil },
	} {
		r := rules()
		edit(&r)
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
		{Violation{Rule: "R3", File: "platform/a.go", Import: "m/internal/a"}, "platform/a.go imports m/internal/a"},
		{Violation{Rule: "R4", File: "internal/hass/a.go", Import: "m/internal/a"}, "internal/hass/a.go imports m/internal/a"},
		{Violation{Rule: "R6", File: "a/a.go", Import: "m/a/testdata/h"}, "a/a.go imports m/a/testdata/h"},
		{Violation{Rule: "R5", File: "cmd/a.go", Import: "m/internal/a"}, "cmd/a.go imports m/internal/a"},
		{Violation{Rule: "R7", File: "e2e/core/a.go", Import: "m/internal/hass"}, "e2e/core/a.go imports m/internal/hass"},
		{Violation{Rule: "R8", File: "server/a.go", Import: "m/platform/adaptertest"}, "server/a.go imports m/platform/adaptertest"},
	} {
		got := tc.v.String()
		if !strings.HasPrefix(got, tc.v.Rule+": ") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q in it", tc.v.Rule, got, tc.want)
		}
	}
}
