// SPDX-License-Identifier: AGPL-3.0-or-later

package fake_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

var _ fake.Reporter = testing.TB(nil)

// A program can use the package without linking the test framework.
func TestTheFakeDoesNotNeedTesting(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, "encoding/json") {
		t.Fatalf("not the dependencies of the package: %v", deps)
	}
	if slices.Contains(deps, "testing") {
		t.Error("platform/fake depends on testing")
	}
}
