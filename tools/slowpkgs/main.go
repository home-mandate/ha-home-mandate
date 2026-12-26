// SPDX-License-Identifier: AGPL-3.0-or-later

// Command slowpkgs prints the Go packages make slow tests (docs/TESTING.md section 6):
// the packages with a file changed against a base revision, and every package that
// imports one of them, directly or not, in its code or in its tests. It is a development
// tool, not part of the binary.
//
// Usage:
//
//	slowpkgs -base origin/main
//
// Changed files are those between the merge base of -base and HEAD and the working tree,
// untracked files included. A changed go.mod or go.sum selects every package. Without any
// changed file it prints ./... (everything); with changed files none of which belongs to a
// package (documentation, say) it prints nothing.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// all is what slowpkgs prints when every package is to be tested.
const all = "./..."

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("slowpkgs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "origin/main", "revision to compare with")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return exitUsage
	}
	selected, err := find(*base)
	if err != nil {
		fmt.Fprintln(stderr, "slowpkgs:", err)
		return exitError
	}
	for _, p := range selected {
		fmt.Fprintln(stdout, p)
	}
	return exitOK
}

// find asks git for the changed files and go list for the packages and selects.
func find(base string) ([]string, error) {
	root, err := output("git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	changed, err := changedFiles(base)
	if err != nil {
		return nil, err
	}
	listed, err := output("go", "list", "-e", "-json", "./...")
	if err != nil {
		return nil, err
	}
	pkgs, err := decodePackages(strings.NewReader(listed))
	if err != nil {
		return nil, err
	}
	return selectPackages(strings.TrimSpace(root), pkgs, changed, exists), nil
}

// changedFiles lists the files changed between the merge base of base and HEAD and the
// working tree, untracked ones included, relative to the top of the repository.
func changedFiles(base string) ([]string, error) {
	mergeBase, err := output("git", "merge-base", base, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("no merge base with %s: %w", base, err)
	}
	// --no-renames: a moved file is a deletion in its old package and an addition in the
	// new one, and both packages are tested. -z: names come unquoted, whatever they hold.
	diff, err := output("git", "diff", "-z", "--no-renames", "--name-only", strings.TrimSpace(mergeBase))
	if err != nil {
		return nil, err
	}
	untracked, err := output("git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name")
	if err != nil {
		return nil, err
	}
	return append(names(diff), names(untracked)...), nil
}

// names splits NUL-separated command output into its names.
func names(s string) []string {
	var out []string
	for _, n := range strings.Split(s, "\x00") {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// output runs a command and returns its standard output; on failure the error carries
// its standard error.
func output(name string, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// pkg is what slowpkgs needs of go list -json.
type pkg struct {
	ImportPath   string
	Dir          string
	Imports      []string
	TestImports  []string
	XTestImports []string
}

// decodePackages reads the stream of JSON objects go list -json writes.
func decodePackages(r io.Reader) ([]pkg, error) {
	var out []pkg
	dec := json.NewDecoder(r)
	for {
		var p pkg
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading go list: %w", err)
		}
		out = append(out, p)
	}
}

// exists reports whether path names a file or directory.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// selectPackages returns the import paths to test, sorted: the packages that own a
// changed file (the package of its directory or of the nearest directory above it) and
// all packages that import them, in code or tests, directly or not. root is the top of
// the repository; changed are paths relative to it; exists tells whether a path is there.
// A deleted Go file outside every package and outside testdata may have been a whole
// package that others still import, which go list no longer names: everything then.
func selectPackages(root string, pkgs []pkg, changed []string, exists func(string) bool) []string {
	if len(changed) == 0 {
		return []string{all}
	}
	byDir := map[string]string{}
	for _, p := range pkgs {
		byDir[filepath.Clean(p.Dir)] = p.ImportPath
	}
	picked := map[string]bool{}
	var queue []string
	for _, f := range changed {
		if f == "go.mod" || f == "go.sum" {
			return []string{all}
		}
		if _, ok := byDir[filepath.Dir(filepath.Join(root, f))]; !ok && removedPackageFile(root, f, exists) {
			return []string{all}
		}
		if p, ok := owner(byDir, filepath.Clean(root), f); ok && !picked[p] {
			picked[p] = true
			queue = append(queue, p)
		}
	}
	importers := map[string][]string{}
	for _, p := range pkgs {
		for _, imp := range slices.Concat(p.Imports, p.TestImports, p.XTestImports) {
			importers[imp] = append(importers[imp], p.ImportPath)
		}
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, imp := range importers[p] {
			if !picked[imp] {
				picked[imp] = true
				queue = append(queue, imp)
			}
		}
	}
	out := make([]string, 0, len(picked))
	for p := range picked {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// removedPackageFile reports whether f is a Go file that is gone and was in no testdata
// directory.
func removedPackageFile(root, f string, exists func(string) bool) bool {
	if filepath.Ext(f) != ".go" || exists(filepath.Join(root, f)) {
		return false
	}
	return !slices.Contains(strings.Split(filepath.ToSlash(f), "/"), "testdata")
}

// owner returns the package whose directory holds file, or the nearest one above it
// within root (a changed file in testdata belongs to the package above it).
func owner(byDir map[string]string, root, file string) (string, bool) {
	dir := filepath.Dir(filepath.Join(root, file))
	for {
		if p, ok := byDir[dir]; ok {
			return p, true
		}
		if dir == root || !strings.HasPrefix(dir, root+string(filepath.Separator)) {
			return "", false
		}
		dir = filepath.Dir(dir)
	}
}
