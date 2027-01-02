// SPDX-License-Identifier: AGPL-3.0-or-later

package boundary

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// homeAssistant finds the name of the platform in a text, however it is written.
var homeAssistant = regexp.MustCompile(`(?i)home[ _-]?assistant`)

// textsNaming returns every string of the Go files below dirs of root that names Home
// Assistant, as "file:line: text". Every string counts, not only those of log calls: the
// text of an error reaches the log through whoever logs it. Left out are the directories
// skip, tests, and comments.
func textsNaming(root string, dirs, skip []string) ([]string, error) {
	var found []string
	files := 0
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(dir)), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if skipDir(d.Name()) || slices.Contains(skip, rel) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			files++
			set := token.NewFileSet()
			f, err := parser.ParseFile(set, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if text, err := strconv.Unquote(lit.Value); err == nil && homeAssistant.MatchString(text) {
					found = append(found, fmt.Sprintf("%s:%d: %s", rel, set.Position(lit.Pos()).Line, text))
				}
				return true
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if files == 0 {
		return nil, fmt.Errorf("no Go file below %v", dirs)
	}
	return found, nil
}

// The core does not know which platform it runs on: what it logs or returns as an error
// speaks of the platform, or names the adapter. Not looked for are "Ingress" and
// "Supervisor" (server/listen.go, internal/api/api.go): they name how the gateway runs as an
// app of Home Assistant, a feature of the core until the adapter brings its own. Nor are the
// texts for people looked at (internal/i18n/messages): they still name Home Assistant.
func TestNoTextOfTheCoreNamesHomeAssistant(t *testing.T) {
	found, err := textsNaming(filepath.Join("..", ".."), []string{"server", "internal", "platform", "tools/fakegateway"},
		[]string{"internal/hass", "internal/hassconfig", "internal/boundary"}) // the adapter, and this check
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Error(f)
	}
}

func TestTextsNaming(t *testing.T) {
	root := t.TempDir()
	for name, src := range map[string]string{
		"core/a.go": "package core\n\n// Home Assistant in a comment.\nfunc f() {\n\tlogger.Warn(\"Home Assistant is away\", \"error\", err)\n" +
			"\tlogger.Warn(\"the platform is away\")\n\terr = fmt.Errorf(`home assistant: %w`, err)\n}\n\nconst late = \"homeassistant late\"\n",
		"core/a_test.go":      "package core\n\nconst x = \"Home Assistant\"\n",
		"core/adapter/b.go":   "package adapter\n\nconst x = \"Home Assistant\"\n",
		"core/testdata/c.go":  "package c\n\nconst x = \"Home Assistant\"\n",
		"elsewhere/d.go":      "package d\n\nconst x = \"Home Assistant\"\n",
		"core/notes.markdown": "Home Assistant",
	} {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	found, err := textsNaming(root, []string{"core"}, []string{"core/adapter"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"core/a.go:5: Home Assistant is away", "core/a.go:7: home assistant: %w", "core/a.go:10: homeassistant late"}; !slices.Equal(found, want) {
		t.Errorf("found %q, want %q", found, want)
	}
	if _, err := textsNaming(root, []string{"core/testdata"}, nil); err == nil {
		t.Error("a search without a file to look at finds nothing wrong")
	}
}
