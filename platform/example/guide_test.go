// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The guide shows code of this package and names things of the contract. These tests keep it
// true: a change here or there that the guide does not follow fails.

const (
	guide = "../../docs/adapters.md"
	// program is the gateway the guide builds on the example, which runs in a test of server.
	program = "../../server/build_test.go"
)

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// flat is code without its indentation, so that a part of a function is found again.
func flat(code string) string {
	lines := strings.Split(strings.Trim(code, "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return "\n" + strings.Join(lines, "\n") + "\n"
}

var (
	goBlock = regexp.MustCompile("(?s)```go\n(.*?)```")
	fence   = regexp.MustCompile("(?m)^[ \t]*(?:```|~~~)(.*)$")
)

// oddFences returns the openings of blocks in text that are neither Go, which is compared
// with the source, nor commands, which are not.
func oddFences(text string) []string {
	var odd []string
	inside := false
	for _, m := range fence.FindAllStringSubmatch(text, -1) {
		if inside = !inside; inside && m[0] != "```go" && m[0] != "```bash" {
			odd = append(odd, m[0])
		}
	}
	if inside {
		odd = append(odd, "a block without an end")
	}
	return odd
}

func TestOddFences(t *testing.T) {
	for text, want := range map[string]int{
		"```go\na()\n```\n```bash\nls\n```": 0, "": 0,
		"```golang\na()\n```": 1, "```\na()\n```": 1, "```go \na()\n```": 1, "~~~go\na()\n~~~": 1, "  ```go\na()\n  ```": 1, "```go\na()\n": 1,
	} {
		if odd := oddFences(text); len(odd) != want {
			t.Errorf("%q: %q, want %d", text, odd, want)
		}
	}
}

// strange returns the Go code of text that is in none of sources, and how much there is.
func strange(text string, sources []string) (missing []string, blocks int) {
	for _, m := range goBlock.FindAllStringSubmatch(text, -1) {
		blocks++
		if !slices.ContainsFunc(sources, func(s string) bool { return strings.Contains(flat(s), flat(m[1])) }) {
			missing = append(missing, m[1])
		}
	}
	return missing, blocks
}

func TestStrange(t *testing.T) {
	source := "func a() {\n\tb()\n\tc()\n}\n"
	for text, want := range map[string]int{
		"```go\n\tb()\n\tc()\n```": 0, "```go\nfunc a() {\n```": 0,
		"```go\n\tb()\n\td()\n```": 1, "```go\n\tb(\n```": 1, "```go\n\tc()\n\tb()\n```": 1,
	} {
		if missing, blocks := strange(text, []string{source}); blocks != 1 || len(missing) != want {
			t.Errorf("%q: %d of %d are missing, want %d", text, len(missing), blocks, want)
		}
	}
}

func TestTheCodeOfTheGuideIsTheExample(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var sources []string
	for _, f := range append(files, program) {
		sources = append(sources, read(t, f))
	}
	text := read(t, guide)
	if odd := oddFences(text); len(odd) > 0 {
		t.Errorf("blocks nobody compares: %q", odd)
	}
	missing, blocks := strange(text, sources)
	for _, m := range missing {
		t.Errorf("not in the source of the example:\n%s", m)
	}
	if blocks < 15 {
		t.Errorf("only %d pieces of code: is this the guide?", blocks)
	}
}

// exported returns the exported names of the package in dir, those of fields and methods as
// Type.Name, each with the kind of its declaration.
func exported(t *testing.T, dir string) map[string]token.Token {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]token.Token{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					out[d.Name.Name] = token.FUNC
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					addSpec(out, d.Tok, s)
				}
			}
		}
	}
	return out
}

func addSpec(out map[string]token.Token, kind token.Token, s ast.Spec) {
	switch s := s.(type) {
	case *ast.ValueSpec:
		for _, n := range s.Names {
			out[n.Name] = kind
		}
	case *ast.TypeSpec:
		out[s.Name.Name] = kind
		var members *ast.FieldList
		switch typ := s.Type.(type) {
		case *ast.StructType:
			members = typ.Fields
		case *ast.InterfaceType:
			members = typ.Methods
		default:
			return
		}
		for _, m := range members.List {
			for _, n := range m.Names {
				out[s.Name.Name+"."+n.Name] = token.VAR
			}
		}
	}
}

var (
	contractName = regexp.MustCompile(`\bplatform\.([A-Z]\w*(?:\.[A-Z]\w*)?)`)
	member       = regexp.MustCompile("`((?:Host|Parts|SignIn|ChannelDirectory|Frontend)\\.[A-Z]\\w*)`")
)

// unknownNames returns what text names of the contract that is not in names.
func unknownNames(text string, names map[string]token.Token) (unknown []string, seen int) {
	for _, m := range slices.Concat(contractName.FindAllStringSubmatch(text, -1), member.FindAllStringSubmatch(text, -1)) {
		seen++
		// Host has what its parts have.
		_, rest, _ := strings.Cut(m[1], "Host.")
		_, known := names[m[1]]
		if _, directory := names["DirectoryHost."+rest]; directory {
			known = true
		}
		if _, inbox := names["Inbox."+rest]; inbox {
			known = true
		}
		if !known {
			unknown = append(unknown, m[1])
		}
	}
	return unknown, seen
}

// untold returns the constants and errors of the contract that an adapter has to know and
// text does not have: every outcome in the table of outcomes, every error in any table or
// sentence.
func untold(text string, names map[string]token.Token) []string {
	var out []string
	for name, kind := range names {
		told := true
		switch {
		case kind == token.CONST && strings.HasPrefix(name, "Outcome"):
			told = strings.Contains(text, "\n| `platform."+name+"` |")
		case kind == token.VAR && strings.HasPrefix(name, "Err"):
			told = strings.Contains(text, "`platform."+name+"`")
		}
		if !told {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func TestTheGuideNamesWhatTheContractHas(t *testing.T) {
	names, text := exported(t, ".."), read(t, guide)
	outcomes, sentinels := 0, 0
	for name, kind := range names {
		if kind == token.CONST && strings.HasPrefix(name, "Outcome") {
			outcomes++
		}
		if kind == token.VAR && strings.HasPrefix(name, "Err") {
			sentinels++
		}
	}
	if outcomes < 5 || sentinels < 10 {
		t.Fatalf("%d outcomes and %d errors: is this the contract?", outcomes, sentinels)
	}
	unknown, seen := unknownNames(text, names)
	if len(unknown) > 0 {
		t.Errorf("the contract does not have %q", unknown)
	}
	if seen < 50 {
		t.Errorf("only %d names of the contract: is this the guide?", seen)
	}
	if missing := untold(text, names); len(missing) > 0 {
		t.Errorf("the guide lacks %q", missing)
	}

	// The same look finds what is wrong.
	if got, _ := unknownNames("platform.OutcomeLost platform.State.Reachable `Host.Ring` `Host.States` `Parts.Page`", names); !slices.Equal(got, []string{"OutcomeLost", "State.Reachable", "Host.Ring"}) {
		t.Errorf("unknown names: %q", got)
	}
	less := strings.NewReplacer("| `platform.OutcomeUnknown` |", "", "`platform.ErrGap`", "").Replace(text)
	if got := untold(less, names); !slices.Equal(got, []string{"ErrGap", "OutcomeUnknown"}) {
		t.Errorf("left out: %q", got)
	}
}

// outcomes are the outcomes of the contract by the names the guide has for them.
var outcomes = map[string]platform.Outcome{
	"OutcomeDone": platform.OutcomeDone, "OutcomeNotSent": platform.OutcomeNotSent, "OutcomeRefusedByAdapter": platform.OutcomeRefusedByAdapter,
	"OutcomeRefusedByPlatform": platform.OutcomeRefusedByPlatform, "OutcomeUnknown": platform.OutcomeUnknown,
}

// wrongOutcomes returns the outcomes of which the table in text does not say, in its last
// column, whether the command may have been sent (platform.Outcome.Sent).
func wrongOutcomes(text string) []string {
	var wrong []string
	for name, o := range outcomes {
		says := map[bool]string{true: "Yes", false: "No"}[o.Sent()]
		if !regexp.MustCompile("(?m)^\\| `platform\\." + name + "` \\|.*\\| " + says + " \\|$").MatchString(text) {
			wrong = append(wrong, name)
		}
	}
	slices.Sort(wrong)
	return wrong
}

func TestTheGuideSaysWhatMayHaveBeenSent(t *testing.T) {
	for name, kind := range exported(t, "..") {
		if _, ok := outcomes[name]; !ok && kind == token.CONST && strings.HasPrefix(name, "Outcome") {
			t.Errorf("%s is not compared", name)
		}
	}
	text := read(t, guide)
	if wrong := wrongOutcomes(text); len(wrong) > 0 {
		t.Errorf("the table of outcomes is wrong about %q", wrong)
	}
	// The same look finds what is wrong.
	swapped := strings.NewReplacer(" | Yes |\n", " | No |\n", " | No |\n", " | Yes |\n").Replace(text)
	if wrong := wrongOutcomes(swapped); len(wrong) != len(outcomes) {
		t.Errorf("with every answer swapped only %q are wrong", wrong)
	}
}

var (
	link    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	heading = regexp.MustCompile(`(?m)^#+ (.+)$`)
	noSlug  = regexp.MustCompile(`[^a-z0-9 -]`)
)

// deadLinks returns the links of text that lead to no file seen from dir and to no heading,
// and how many links there are.
func deadLinks(text, dir string) (dead []string, seen int) {
	anchors := map[string]bool{}
	for _, h := range heading.FindAllStringSubmatch(text, -1) {
		anchors["#"+strings.ReplaceAll(noSlug.ReplaceAllString(strings.ToLower(h[1]), ""), " ", "-")] = true
	}
	for _, m := range link.FindAllStringSubmatch(text, -1) {
		seen++
		to := m[1]
		if strings.HasPrefix(to, "https://") || anchors[to] {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, to)); errors.Is(err, fs.ErrNotExist) {
			dead = append(dead, to)
		}
	}
	return dead, seen
}

func TestTheLinksOfTheGuideLeadSomewhere(t *testing.T) {
	dead, seen := deadLinks(read(t, guide), filepath.Dir(guide))
	if len(dead) > 0 {
		t.Errorf("dead links: %q", dead)
	}
	if seen < 25 {
		t.Errorf("only %d links: is this the guide?", seen)
	}
	const text = "# 1. A name\n[a](#1-a-name) [b](#2-none) [c](%s) [d](none.go)"
	if got, seen := deadLinks(fmt.Sprintf(text, "bus.go"), "."); seen != 4 || !slices.Equal(got, []string{"#2-none", "none.go"}) {
		t.Errorf("dead links: %q of %d", got, seen)
	}
}
