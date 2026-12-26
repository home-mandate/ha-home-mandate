// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const mod = "example.com/m"

// tree is a small module: app imports lib, lib imports util, tool only imports util in
// its tests, and other stands alone.
func tree(root string) []pkg {
	return []pkg{
		{ImportPath: mod + "/util", Dir: filepath.Join(root, "util")},
		{ImportPath: mod + "/lib", Dir: filepath.Join(root, "lib"), Imports: []string{mod + "/util", "fmt"}},
		{ImportPath: mod + "/app", Dir: filepath.Join(root, "cmd", "app"), Imports: []string{mod + "/lib"}},
		{ImportPath: mod + "/tool", Dir: filepath.Join(root, "tool"), XTestImports: []string{mod + "/util"}},
		{ImportPath: mod + "/other", Dir: filepath.Join(root, "other"), TestImports: []string{"testing"}},
	}
}

func TestSelectPackages(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")
	for _, tc := range []struct {
		name    string
		changed []string
		want    []string
	}{
		{"no change tests everything", nil, []string{all}},
		{"a change goes up to every importer, test imports too", []string{"util/u.go"},
			[]string{mod + "/app", mod + "/lib", mod + "/tool", mod + "/util"}},
		{"a package nobody imports stays alone", []string{"other/o_test.go"}, []string{mod + "/other"}},
		{"a file in testdata belongs to the package above", []string{"lib/testdata/fuzz/FuzzX/abc"},
			[]string{mod + "/app", mod + "/lib"}},
		{"a file outside every package selects nothing", []string{"docs/TESTING.md", "README.md"}, []string{}},
		{"go.mod tests everything", []string{"docs/a.md", "go.mod"}, []string{all}},
		{"go.sum tests everything", []string{"go.sum"}, []string{all}},
		{"a file of the same name next to the repository is not in it", []string{"../repo2/util/u.go"}, []string{}},
		{"two changes are unified", []string{"cmd/app/main.go", "lib/l.go", "lib/l2.go"},
			[]string{mod + "/app", mod + "/lib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selectPackages(root, tree(root), tc.changed)
			if !slices.Equal(got, tc.want) {
				t.Errorf("selectPackages(%v) = %v, want %v", tc.changed, got, tc.want)
			}
		})
	}
}

func TestDecodePackages(t *testing.T) {
	got, err := decodePackages(strings.NewReader(`{"ImportPath":"a","Dir":"/r/a","Imports":["b"]}
{"ImportPath":"b","Dir":"/r/b","TestImports":["c"],"XTestImports":["a"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ImportPath != "a" || got[0].Dir != "/r/a" || !slices.Equal(got[0].Imports, []string{"b"}) ||
		!slices.Equal(got[1].TestImports, []string{"c"}) || !slices.Equal(got[1].XTestImports, []string{"a"}) {
		t.Errorf("decodePackages = %+v", got)
	}
	if _, err := decodePackages(strings.NewReader(`{"ImportPath":`)); err == nil {
		t.Error("a broken stream decoded without an error")
	}
}

func TestLines(t *testing.T) {
	if got := lines("a b.go\n\nc.go\n"); !slices.Equal(got, []string{"a b.go", "c.go"}) {
		t.Errorf("lines = %q", got)
	}
}

func TestRunRefusesArguments(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"extra"}, &out, &errOut); code != exitUsage {
		t.Errorf("run(extra) = %d, want %d", code, exitUsage)
	}
	if code := run([]string{"-nope"}, &out, &errOut); code != exitUsage {
		t.Errorf("run(-nope) = %d, want %d", code, exitUsage)
	}
}

// module writes a module with the packages lib, app (importing lib) and other, commits
// it and makes it the working directory.
func module(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.com/m\n\ngo 1.24\n")
	write(t, dir, "lib/lib.go", "package lib\n\nfunc F() int { return 1 }\n")
	write(t, dir, "app/app.go", "package app\n\nimport \"example.com/m/lib\"\n\nvar X = lib.F()\n")
	write(t, dir, "other/other.go", "package other\n")
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	return dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestRunInARepository(t *testing.T) {
	dir := module(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"-base", "main"}, &out, &errOut); code != exitOK || out.String() != all+"\n" {
		t.Fatalf("without a change: %d %q %q, want everything", code, out.String(), errOut.String())
	}

	write(t, dir, "lib/lib.go", "package lib\n\nfunc F() int { return 2 }\n")
	write(t, dir, "other/new_test.go", "package other\n")
	out.Reset()
	if code := run([]string{"-base", "main"}, &out, &errOut); code != exitOK {
		t.Fatalf("run = %d: %s", code, errOut.String())
	}
	want := "example.com/m/app\nexample.com/m/lib\nexample.com/m/other\n"
	if out.String() != want {
		t.Errorf("a changed and an untracked file: %q, want %q", out.String(), want)
	}
}

func TestRunWithoutTheBase(t *testing.T) {
	module(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"-base", "no-such-branch"}, &out, &errOut); code != exitError {
		t.Errorf("run = %d, want %d", code, exitError)
	}
	if !strings.Contains(errOut.String(), "no merge base with no-such-branch") {
		t.Errorf("error = %q, want it to name the base", errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("printed %q although it failed", out.String())
	}
}
