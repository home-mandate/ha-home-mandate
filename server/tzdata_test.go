// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// The image has no time zones of its own, and without one nothing is decided: the gateway
// brings them along itself, not only because a module it uses happens to, and so does every
// program that is built on this package.
func TestTheGatewayBringsTheTimeZones(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "server.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	var imports []string
	for _, i := range file.Imports {
		imports = append(imports, i.Path.Value)
	}
	if !slices.Contains(imports, `"time/tzdata"`) {
		t.Errorf("server.go does not import time/tzdata: %v", imports)
	}
}
