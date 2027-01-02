// SPDX-License-Identifier: AGPL-3.0-or-later

// Package boundary keeps the gateway's core apart from the Home Assistant adapter, so that
// they can become two modules (docs/ARCHITECTURE.md, "Boundaries"). Check reads the imports of
// every Go file of the repository, whatever its build tags, and reports a file that crosses
// a boundary:
//
//   - R1: only the adapter itself and the directories that wire it up (cmd, e2e, tools and
//     the adapter's configuration) import the adapter or its configuration. The package
//     server, the gateway itself, belongs to the core.
//   - R3: the platform package and the packages below it import nothing but the standard
//     library and each other: they become the public contract between core and adapters.
//   - R4: the adapter imports no package of the core, only the platform package; its tests
//     may also run it under the package server.
//   - R5: the program and the adapter's configuration use the core through the packages
//     server and platform alone, as they will have to once the core is another module.
//   - R6: nothing imports a package below a directory the go tool ignores in patterns
//     (testdata, _x, .x): it builds, but its own imports are not read here.
//   - R7: the core's own tests and tools below directories that may import the adapter (the
//     end-to-end tests without Home Assistant, the program they run) belong to the core:
//     they import neither the adapter nor what may import it.
//   - R8: only test files import the packages that test (platform/adaptertest) or are
//     written to be read (platform/example): they are in no program.
//
// Test files count like any other: the tests move with their packages. R2 was the check of
// a list of files excepted from R1, which is gone.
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
	CoreOnly     []string // directories below AdapterUsers that belong to the core; R7
	TestOnly     []string // directories of packages for tests, e.g. platform/adaptertest; R8
}

// Violation is a file that crosses a boundary.
type Violation struct {
	Rule   string // R1 or R3 to R8
	File   string // relative to the root, with slashes
	Import string // the import that crosses it
}

func (v Violation) String() string {
	switch v.Rule {
	case "R1":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the core must not import the adapter or what may import it (use the platform package)"
	case "R3":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the platform package imports only the standard library"
	case "R5":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the program uses the core through the packages server and platform only"
	case "R7":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the tests and tools that move with the core know no Home Assistant"
	case "R8":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; only tests use this package"
	case "R6":
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the imports of a package below testdata, _x or .x are not checked"
	default:
		return v.Rule + ": " + v.File + " imports " + v.Import + "; the adapter imports only the platform package of this module (its tests also server)"
	}
}

// Check reports every violation below root, files in walk order. It fails on a file it cannot
// parse, and on rules that would check nothing: a directory of the rules that does not
// exist, or no Go file.
func Check(root string, r Rules) ([]Violation, error) {
	if r.Module == "" || r.Adapter == "" || r.Leaf == "" || r.Gateway == "" || len(r.Wiring) == 0 {
		return nil, errors.New("boundary: Module, Adapter, Leaf, Gateway and Wiring are required")
	}
	for _, dir := range slices.Concat([]string{r.Adapter, r.Leaf, r.Gateway}, r.Wiring, r.CoreOnly, r.TestOnly) {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir))); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("boundary: %s is not a directory below %s", dir, root)
		}
	}
	sawGo := false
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
		found = append(found, r.file(rel, imports)...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawGo {
		return nil, fmt.Errorf("boundary: no Go file below %s", root)
	}
	return found, nil
}

// file checks the imports of one file.
func (r Rules) file(rel string, imports []string) []Violation {
	dir := path.Dir(rel)
	var found []Violation
	for _, imp := range imports {
		if !strings.HasSuffix(rel, "_test.go") && !r.testOnly(dir) && r.testOnly(strings.TrimPrefix(imp, r.Module+"/")) {
			found = append(found, Violation{Rule: "R8", File: rel, Import: imp})
		}
		switch {
		case r.unread(imp):
			found = append(found, Violation{Rule: "R6", File: rel, Import: imp})
		case within(dir, r.Leaf):
			if !isStd(imp) && !within(imp, r.Module+"/"+r.Leaf) {
				found = append(found, Violation{Rule: "R3", File: rel, Import: imp})
			}
		case within(dir, r.Adapter):
			if within(imp, r.Module) && !r.forAdapter(imp, strings.HasSuffix(rel, "_test.go")) {
				found = append(found, Violation{Rule: "R4", File: rel, Import: imp})
			}
		case r.wires(dir):
			if within(imp, r.Module) && !r.forWiring(imp) {
				found = append(found, Violation{Rule: "R5", File: rel, Import: imp})
			}
		case r.coreOnly(dir):
			if r.adapterSide(imp) {
				found = append(found, Violation{Rule: "R7", File: rel, Import: imp})
			}
		case r.usesAdapter(dir):
		case r.adapterSide(imp):
			found = append(found, Violation{Rule: "R1", File: rel, Import: imp})
		}
	}
	return found
}

// wires reports whether dir builds the program of the core and the adapter.
func (r Rules) wires(dir string) bool {
	return slices.ContainsFunc(r.Wiring, func(w string) bool { return within(dir, w) })
}

// usesAdapter reports whether dir may import the adapter.
func (r Rules) usesAdapter(dir string) bool {
	return slices.ContainsFunc(r.AdapterUsers, func(u string) bool { return within(dir, u) })
}

// coreOnly reports whether dir belongs to the core although it lies below AdapterUsers.
func (r Rules) coreOnly(dir string) bool {
	return slices.ContainsFunc(r.CoreOnly, func(c string) bool { return within(dir, c) })
}

// testOnly reports whether dir holds a package for tests.
func (r Rules) testOnly(dir string) bool {
	return slices.ContainsFunc(r.TestOnly, func(t string) bool { return within(dir, t) })
}

// unread reports whether an import is a package of the module that Check skips.
func (r Rules) unread(imp string) bool {
	dir, ok := strings.CutPrefix(imp, r.Module+"/")
	return ok && slices.ContainsFunc(strings.Split(dir, "/"), skipDir)
}

// adapterSide reports whether an import is the adapter or what may import it.
func (r Rules) adapterSide(imp string) bool {
	dir, ok := strings.CutPrefix(imp, r.Module+"/")
	return ok && (within(dir, r.Adapter) || r.wires(dir) || r.usesAdapter(dir) && !r.coreOnly(dir))
}

// forAdapter reports whether the adapter may import imp: itself and the platform package,
// and its tests also the gateway.
func (r Rules) forAdapter(imp string, test bool) bool {
	return within(imp, r.Module+"/"+r.Adapter) || within(imp, r.Module+"/"+r.Leaf) || test && imp == r.Module+"/"+r.Gateway
}

// forWiring reports whether the program may import imp: the gateway, the platform package,
// the adapter and its configuration.
func (r Rules) forWiring(imp string) bool {
	return imp == r.Module+"/"+r.Gateway || within(imp, r.Module+"/"+r.Leaf) || within(imp, r.Module+"/"+r.Adapter) ||
		r.wires(strings.TrimPrefix(imp, r.Module+"/"))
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
