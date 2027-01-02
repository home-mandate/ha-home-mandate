// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The program answers approval requests for whoever reaches its control port and lets people
// in with one password: neither it nor the house may ever be part of a release.

const (
	// repoRoot is the module root, seen from this package.
	repoRoot = "../.."
	module   = "github.com/home-mandate/ha-home-mandate/"
	released = "./cmd/home-mandate"
)

// forTests are the packages no release contains.
var forTests = []string{module + "platform/fake", module + "platform/adaptertest", module + "platform/example", module + "tools", module + "e2e"}

// dependencies are the packages that are built into pkg.
func dependencies(t *testing.T, pkg string) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", pkg)
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

func isForTests(pkg string) bool {
	return slices.ContainsFunc(forTests, func(p string) bool { return pkg == p || strings.HasPrefix(pkg, p+"/") })
}

func TestTheReleasedProgramContainsNothingForTests(t *testing.T) {
	deps := dependencies(t, released)
	if !slices.Contains(deps, module+"server") {
		t.Fatalf("not the dependencies of the program: %v", deps)
	}
	for _, d := range deps {
		if isForTests(d) {
			t.Errorf("%s contains %s", released, d)
		}
	}
	// The same look at this program finds the house, so a green result is no empty search.
	if !slices.ContainsFunc(dependencies(t, "./tools/fakegateway"), isForTests) {
		t.Error("the look at the dependencies finds nothing for tests in the program for tests")
	}
}

var (
	commandEnd   = regexp.MustCompile(`\n|&&|;`)
	goBuild      = regexp.MustCompile(`\bgo (build|install)\b`)
	localPackage = regexp.MustCompile(`\./[A-Za-z0-9_./-]+`)
)

// builds are the packages that text builds with the go command.
func builds(text string) []string {
	text = strings.ReplaceAll(text, "\\\n", " ") // one line for each command
	var out []string
	for _, command := range commandEnd.Split(text, -1) {
		if goBuild.MatchString(command) {
			out = append(out, localPackage.FindAllString(command, -1)...)
		}
	}
	return out
}

func TestBuilds(t *testing.T) {
	got := builds("RUN go mod download\nRUN CGO_ENABLED=0 go build -trimpath \\\n  -o /out/x ./cmd/x\nrun: go install ./tools/y && go vet ./...\n")
	if want := []string{"./cmd/x", "./tools/y"}; !slices.Equal(got, want) {
		t.Errorf("builds = %v, want %v", got, want)
	}
}

func TestTheReleaseBuildsNothingForTests(t *testing.T) {
	workflows, err := filepath.Glob(filepath.Join(repoRoot, ".github/workflows/release*.yml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no release workflow: %v", err)
	}
	for _, file := range append(workflows, filepath.Join(repoRoot, "Dockerfile")) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, word := range []string{"fakegateway", "platform/fake", "platform/adaptertest", "platform/example", "e2e/core"} {
			if strings.Contains(text, word) {
				t.Errorf("%s names %s", file, word)
			}
		}
		for _, pkg := range builds(text) {
			if pkg != released {
				t.Errorf("%s builds %s", file, pkg)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if got := builds(string(data)); !slices.Equal(got, []string{released}) {
		t.Errorf("the image is built from %v, want %s alone", got, released)
	}
	// Only the program goes into the image, never the directory of the build.
	if final := string(data)[strings.LastIndex(string(data), "\nFROM "):]; strings.Count(final, "COPY --from=build /out/home-mandate ") != 1 || strings.Contains(final, "/src") {
		t.Errorf("the last stage of the image copies something else:\n%s", final)
	}
}
