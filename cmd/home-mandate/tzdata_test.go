// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// The image has no time zones of its own, and without one nothing is decided: the program
// has them from the package server, which imports them (its TestTheGatewayBringsTheTimeZones).
func TestTheProgramBringsTheTimeZones(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	var imports []string
	for _, i := range file.Imports {
		imports = append(imports, i.Path.Value)
	}
	if !slices.Contains(imports, `"github.com/home-mandate/ha-home-mandate/server"`) {
		t.Errorf("main.go does not import the package server: %v", imports)
	}
}
