// SPDX-License-Identifier: AGPL-3.0-or-later

// Package boundary keeps the gateway's core apart from the Home Assistant adapter while the
// core is cut loose from it (docs/ARCHITECTURE.md, "Boundaries"). Check reads the imports of
// every Go file of the repository, whatever its build tags, and reports a file that crosses
// a boundary:
//
//   - R1: only the adapter itself and the directories that wire it up (cmd, e2e, tools and
//     the adapter's configuration) import the adapter or its configuration. The package
//     server, the gateway itself, belongs to the core. Files of the core that still do are
//     listed one by one in Rules.Allowed; the list only shrinks.
//   - R2: a listed file that no longer needs its entry (it does not import the adapter, it is
//     gone, or another rule allows it) is reported, so the list cannot hide new imports.
//   - R3: the platform package and the packages below it import nothing but the standard
//     library and each other: they become the public contract between core and adapters.
//   - R4: the adapter imports no package of the core, only the platform package.
//   - R5: the program and the adapter's configuration use the core through the packages
//     server and platform alone, as they will have to once the core is another module. Test
//     files are left out.
package boundary

import (
	"bufio"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Rules say where the boundaries run. Paths are relative to the module's root, with slashes.
type Rules struct {
	Module       string   // module path, as in go.mod
	Adapter      string   // directory of the adapter, e.g. internal/hass
	AdapterUsers []string // directories that may import the adapter, e.g. cmd
	Leaf         string   // directory of the platform package
	Gateway      string   // directory of the package that runs the core, e.g. server
	Wiring       []string // directories that build the program of Gateway and Adapter; R5
	Allowed      []string // files of the core that still import the adapter
}

// Violation is a file that crosses a boundary.
type Violation struct {
	Rule   string // R1 … R5
	File   string // relative to the root, with slashes
	Import string // the import that crosses it; empty for R2
}

func (v Violation) String() string {
	switch v.Rule {
	case "R2":
		return v.Rule + ": remove " + v.File + " from the list of files allowed to import the adapter; it does not need the entry any more"
	case "R1":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the core must not import the adapter (use the platform package)"
	case "R3":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the platform package imports only the standard library"
	case "R5":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the program uses the core through the packages server and platform only"
	default:
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the adapter imports only the platform package of this module"
	}
}

// Check reports every violation below root, files in walk order and then the stale entries
// of r.Allowed sorted by name. It fails on a file it cannot parse, and on rules that would
// check nothing: a directory of the rules that does not exist, or no Go file.
func Check(root string, r Rules) ([]Violation, error) {
	if r.Module == "" || r.Adapter == "" || r.Leaf == "" || r.Gateway == "" || len(r.Wiring) == 0 {
		return nil, errors.New("boundary: Module, Adapter, Leaf, Gateway and Wiring are required")
	}
	for _, dir := range append([]string{r.Adapter, r.Leaf, r.Gateway}, r.Wiring...) {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir))); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("boundary: %s is not a directory below %s", dir, root)
		}
	}
	sawGo := false
	allowed := make(map[string]bool, len(r.Allowed))
	for _, f := range r.Allowed {
		allowed[f] = false
	}
	var found []Violation
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && (skipDir(d.Name()) || isModule(p)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		imports, err := importsOf(p)
		if err != nil {
			return fmt.Errorf("boundary: %s: %w", rel, err)
		}
		sawGo = true
		found = append(found, r.file(rel, imports, allowed)...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawGo {
		return nil, fmt.Errorf("boundary: no Go file below %s", root)
	}
	var stale []string
	for f, used := range allowed {
		if !used {
			stale = append(stale, f)
		}
	}
	slices.Sort(stale)
	for _, f := range stale {
		found = append(found, Violation{Rule: "R2", File: f})
	}
	return found, nil
}

// file checks the imports of one file and marks its entry in allowed as needed.
func (r Rules) file(rel string, imports []string, allowed map[string]bool) []Violation {
	dir := path.Dir(rel)
	var found []Violation
	for _, imp := range imports {
		switch {
		case within(dir, r.Leaf):
			if !isStd(imp) && !within(imp, r.Module+"/"+r.Leaf) {
				found = append(found, Violation{Rule: "R3", File: rel, Import: imp})
			}
		case within(dir, r.Adapter):
			if within(imp, r.Module) && !within(imp, r.Module+"/"+r.Adapter) && !within(imp, r.Module+"/"+r.Leaf) {
				found = append(found, Violation{Rule: "R4", File: rel, Import: imp})
			}
		case r.wires(dir):
			if !strings.HasSuffix(rel, "_test.go") && within(imp, r.Module) && !r.forWiring(imp) {
				found = append(found, Violation{Rule: "R5", File: rel, Import: imp})
			}
		case r.adapterSide(imp):
			if slices.ContainsFunc(r.AdapterUsers, func(u string) bool { return within(dir, u) }) {
				continue
			}
			if _, ok := allowed[rel]; ok {
				allowed[rel] = true
				continue
			}
			found = append(found, Violation{Rule: "R1", File: rel, Import: imp})
		}
	}
	return found
}

// wires reports whether dir builds the program of the core and the adapter.
func (r Rules) wires(dir string) bool {
	return slices.ContainsFunc(r.Wiring, func(w string) bool { return within(dir, w) })
}

// adapterSide reports whether an import is the adapter or what wires it up.
func (r Rules) adapterSide(imp string) bool {
	dir, ok := strings.CutPrefix(imp, r.Module+"/")
	return ok && (within(dir, r.Adapter) || r.wires(dir))
}

// forWiring reports whether the program may import imp: the gateway, the platform package,
// the adapter and its configuration.
func (r Rules) forWiring(imp string) bool {
	return imp == r.Module+"/"+r.Gateway || within(imp, r.Module+"/"+r.Leaf) || r.adapterSide(imp)
}

// importsOf returns the import paths of a Go file in source order.
func importsOf(file string) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(f.Imports))
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// isStd reports whether an import path belongs to the standard library: its first element
// has no dot, unlike every module path.
func isStd(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return !strings.Contains(first, ".")
}

// skipDir reports the directories the go tool ignores, and node_modules.
func skipDir(name string) bool {
	return name == "testdata" || name == "vendor" || name == "node_modules" ||
		strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// isModule reports whether dir holds a go.mod: another module, which the go tool leaves out.
func isModule(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	return err == nil
}

// ModulePath reads the module path from root's go.mod: the module line, without a comment
// and with or without quotes.
func ModulePath(root string) (string, error) {
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("boundary: %w", err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line, _, _ := strings.Cut(s.Text(), "//")
		p, ok := strings.CutPrefix(strings.TrimSpace(line), "module ")
		if !ok {
			continue
		}
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, `"`) {
			if p, err = strconv.Unquote(p); err != nil {
				return "", fmt.Errorf("boundary: go.mod: module %w", err)
			}
		}
		if p == "" {
			return "", errors.New("boundary: go.mod: empty module path")
		}
		return p, nil
	}
	if err := s.Err(); err != nil {
		return "", fmt.Errorf("boundary: go.mod: %w", err)
	}
	return "", errors.New("boundary: go.mod names no module")
}
