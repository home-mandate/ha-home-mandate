// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// The image has no time zones of its own, and without one nothing is decided: the program
// brings them along itself, not only because a module it uses happens to.
func TestTheProgramBringsTheTimeZones(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	var imports []string
	for _, i := range file.Imports {
		imports = append(imports, i.Path.Value)
	}
	if !slices.Contains(imports, `"time/tzdata"`) {
		t.Errorf("main.go does not import time/tzdata: %v", imports)
	}
}
