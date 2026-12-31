// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Code outside this module builds a gateway with the packages platform and server alone
// (doc of the package), and the Go tool lets it name no type of an internal package.
func TestTheExportedNamesUseNoInternalType(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset, seen := token.NewFileSet(), 0
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		exported, hidden := exportedNames(file)
		seen += len(exported)
		for _, h := range hidden {
			t.Errorf("%s: %s", name, h)
		}
	}
	if seen < 15 {
		t.Errorf("only %d exported names found", seen)
	}
}

func TestExportedNamesFindsWhatNobodyOutsideCanName(t *testing.T) {
	const head = "package p\n\nimport (\n\t\"m/internal/store\"\n\tother \"m/internal/api\"\n\t\"m/platform\"\n)\n\n"
	for src, want := range map[string]bool{
		"func F(platform.Adapter) error":                 false,
		"func F(s *store.Store)":                         true,
		"func F() []map[string]other.Server":             true,
		"func F() hidden":                                true,
		"func f(s *store.Store)":                         false,
		"type T struct{ S store.Store }":                 true,
		"type T struct{ s store.Store }":                 false,
		"type T struct{ store.Store }":                   true,
		"type T struct{ F func(hidden) }":                true,
		"type t struct{ S store.Store }":                 false,
		"type T = other.Server":                          true,
		"type T interface{ M(store.Store) }":             true,
		"type T int\nfunc (T) M() store.Store":           true,
		"type t int\nfunc (*t) M() store.Store":          false,
		"var V store.Store":                              true,
		"var V = store.Default":                          true,
		"const C = other.C":                              true,
		"func F[T store.Any](T)":                         true,
		"type T struct{ A, B string; C []platform.Kind}": false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "p.go", head+src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if _, hidden := exportedNames(file); (len(hidden) > 0) != want {
			t.Errorf("%s: %v", src, hidden)
		}
	}
}

// exportedNames returns the exported names file declares and those of them that need a name
// nobody outside this module can use.
func exportedNames(file *ast.File) (exported, hidden []string) {
	internal := map[string]bool{}
	for _, imp := range file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if !strings.Contains("/"+path+"/", "/internal/") {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		internal[name] = true
	}
	// check notes name with what it uses; params are its type parameters.
	check := func(name string, params *ast.FieldList, nodes ...ast.Node) {
		exported = append(exported, name)
		for _, n := range nodes {
			for _, h := range hiddenIn(n, internal, params) {
				hidden = append(hidden, fmt.Sprintf("%s uses %s", name, h))
			}
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() && (d.Recv == nil || ast.IsExported(receiver(d.Recv.List[0].Type))) {
				check(d.Name.Name, d.Type.TypeParams, d.Type)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.IsExported() {
						check(s.Name.Name, s.TypeParams, s.Type)
					}
				case *ast.ValueSpec:
					if slices.ContainsFunc(s.Names, (*ast.Ident).IsExported) {
						var nodes []ast.Node
						if s.Type != nil {
							nodes = append(nodes, s.Type)
						}
						for _, v := range s.Values {
							nodes = append(nodes, v)
						}
						check(s.Names[0].Name, nil, nodes...)
					}
				}
			}
		}
	}
	return exported, hidden
}

func receiver(e ast.Expr) string {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return "" // no generic types here
}

// hiddenIn returns the names of internal packages and the unexported types that n uses,
// without the unexported fields of a struct.
func hiddenIn(n ast.Node, internal map[string]bool, params *ast.FieldList) []string {
	var out []string
	own := map[string]bool{}
	if params != nil {
		for _, f := range params.List {
			for _, name := range f.Names {
				own[name.Name] = true
			}
		}
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			// a parameter or a method: its name is no type
			out = append(out, hiddenIn(n.Type, internal, params)...)
			return false
		case *ast.StructType:
			for _, f := range n.Fields.List {
				if len(f.Names) == 0 || slices.ContainsFunc(f.Names, (*ast.Ident).IsExported) {
					out = append(out, hiddenIn(f.Type, internal, params)...)
				}
			}
			return false
		case *ast.SelectorExpr:
			if id, ok := n.X.(*ast.Ident); ok && internal[id.Name] {
				out = append(out, id.Name+"."+n.Sel.Name)
			}
			return false
		case *ast.Ident:
			if !n.IsExported() && types.Universe.Lookup(n.Name) == nil && !own[n.Name] {
				out = append(out, n.Name)
			}
		}
		return true
	})
	return out
}

// The configuration of the core holds nothing of the platform's: no setting of Home
// Assistant and no token. A new field belongs here only if it is the gateway's own.
func TestTheConfigurationHoldsNothingOfThePlatform(t *testing.T) {
	want := []string{"Mode", "InPlatform", "DataDir", "AuditKeyFile", "TLSCert", "TLSKey", "MCPAddr", "Proxy", "PDPAddr", "UIAddr", "UIProxy",
		"PublicURL", "ApprovalTimeout", "ApprovalWait", "LogLevel", "DPoP", "CTWatch", "CTKey"}
	platforms := regexp.MustCompile(`^HA|HomeAssistant|Hass|Supervisor|Ingress|Token|Slug|Browser`)
	var got []string
	for f := range reflect.TypeFor[Config]().Fields() {
		got = append(got, f.Name)
		if platforms.MatchString(f.Name) {
			t.Errorf("%s is the platform's", f.Name)
		}
		if f.Type == reflect.TypeFor[platform.Secret]() && f.Name != "CTKey" {
			t.Errorf("%s is a secret; the platform's stay with its adapter", f.Name)
		}
		if strings.Contains(f.Type.PkgPath(), "/internal/") {
			t.Errorf("%s has the internal type %v", f.Name, f.Type)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("fields %v, want %v", got, want)
	}
}
