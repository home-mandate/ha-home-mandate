// SPDX-License-Identifier: AGPL-3.0-or-later

// Command covercheck enforces per-package statement coverage thresholds on a Go cover
// profile (docs/TESTING.md section 2). It is a development tool, not part of the binary.
//
// Usage:
//
//	covercheck -profile cover.out -default 85 -min internal/pdp=95 -min internal/api=95
//
// -profile can be repeated, one profile for each part of a test run split by package (the
// CI runs the Go tests in parts): the profiles must share the mode, and a package must
// appear in one profile only, so a part that ran it twice is found.
//
// A -min key matches the package whose import path ends with "/key" and its
// sub-packages; if several keys match, the highest threshold applies.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	exitOK    = 0
	exitBelow = 1
	exitUsage = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type counts struct {
	covered, total int
}

func (c counts) percent() float64 {
	return 100 * float64(c.covered) / float64(c.total)
}

// profiles collects repeated -profile flags.
type profiles []string

func (p *profiles) String() string { return strings.Join(*p, ",") }

func (p *profiles) Set(v string) error {
	if v == "" {
		return errors.New("want a file name")
	}
	*p = append(*p, v)
	return nil
}

// thresholds collects repeated -min key=percent flags.
type thresholds map[string]float64

func (t thresholds) String() string { return fmt.Sprint(map[string]float64(t)) }

func (t thresholds) Set(v string) error {
	key, value, ok := strings.Cut(v, "=")
	if !ok || key == "" {
		return fmt.Errorf("want package=percent, got %q", v)
	}
	p, err := parsePercent(value)
	if err != nil {
		return err
	}
	t[key] = p
	return nil
}

func parsePercent(s string) (float64, error) {
	p, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(p) || p < 0 || p > 100 {
		return 0, fmt.Errorf("want a percentage between 0 and 100, got %q", s)
	}
	return p, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("covercheck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var paths profiles
	flags.Var(&paths, "profile", "cover profile written by go test -coverprofile, repeatable")
	defaultMin := flags.String("default", "85", "threshold for packages without -min")
	mins := thresholds{}
	flags.Var(mins, "min", "package=percent, repeatable")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	fallback, err := parsePercent(*defaultMin)
	if err != nil || len(paths) == 0 {
		fmt.Fprintln(stderr, "covercheck: -profile and a valid -default are required")
		return exitUsage
	}
	pkgs, err := loadProfiles(paths)
	if err != nil {
		fmt.Fprintln(stderr, "covercheck:", err)
		return exitUsage
	}
	return report(pkgs, mins, fallback, stdout, stderr)
}

// loadProfiles reads every profile and joins their packages. The profiles must share the
// mode, and no package may appear in two of them.
func loadProfiles(paths []string) (map[string]counts, error) {
	all := map[string]counts{}
	from := map[string]string{}
	mode := ""
	for _, name := range paths {
		m, pkgs, err := readProfile(name)
		if err != nil {
			return nil, err
		}
		if mode == "" {
			mode = m
		} else if m != mode {
			return nil, fmt.Errorf("%s has mode %q, %s has mode %q", name, m, paths[0], mode)
		}
		for pkg, c := range pkgs {
			if other, ok := from[pkg]; ok {
				return nil, fmt.Errorf("package %s is in %s and in %s", pkg, other, name)
			}
			all[pkg], from[pkg] = c, name
		}
	}
	return all, nil
}

func readProfile(name string) (string, map[string]counts, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	mode, pkgs, err := parseProfile(f)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", name, err)
	}
	return mode, pkgs, nil
}

func report(pkgs map[string]counts, mins thresholds, fallback float64, stdout, stderr io.Writer) int {
	code := exitOK
	used := map[string]bool{}
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range pkgs {
			if !yield(name) {
				return
			}
		}
	})
	for _, pkg := range names {
		want := fallback
		matched := false
		for key, p := range mins {
			if !matches(pkg, key) {
				continue
			}
			// The strictest matching threshold wins, independent of map order.
			if !matched || p > want {
				want = p
			}
			matched, used[key] = true, true
		}
		got := pkgs[pkg].percent()
		if got < want {
			fmt.Fprintf(stdout, "FAIL %5.1f%% < %g%%  %s\n", got, want, pkg)
			code = exitBelow
		} else {
			fmt.Fprintf(stdout, "ok   %5.1f%% ≥ %g%%  %s\n", got, want, pkg)
		}
	}
	for key := range mins {
		if !used[key] {
			// A threshold for a package that does not exist (yet) or has no tests.
			fmt.Fprintf(stderr, "covercheck: no coverage for %s\n", key)
			code = exitBelow
		}
	}
	return code
}

// matches reports whether pkg is the package key or one of its sub-packages, e.g.
// key "internal/api" matches ".../internal/api" and ".../internal/api/handlers".
func matches(pkg, key string) bool {
	return pkg == key || strings.HasSuffix(pkg, "/"+key) || strings.Contains(pkg+"/", "/"+key+"/")
}

// parseProfile returns the mode and sums statements per package. Blocks listed more than
// once count as covered if any listing has a non-zero count.
func parseProfile(r io.Reader) (string, map[string]counts, error) {
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "mode: ") {
		return "", nil, errors.New("profile does not start with a mode line")
	}
	mode := strings.TrimPrefix(scanner.Text(), "mode: ")
	type block struct {
		stmts   int
		covered bool
	}
	blocks := map[string]block{}
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return "", nil, fmt.Errorf("malformed line %q", line)
		}
		stmts, err1 := strconv.Atoi(fields[1])
		hits, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || stmts < 0 || hits < 0 || !strings.Contains(fields[0], ".go:") {
			return "", nil, fmt.Errorf("malformed line %q", line)
		}
		b := blocks[fields[0]]
		blocks[fields[0]] = block{stmts: stmts, covered: b.covered || hits > 0}
	}
	if err := scanner.Err(); err != nil {
		return "", nil, err
	}
	if len(blocks) == 0 {
		return "", nil, errors.New("profile has no blocks")
	}
	pkgs := map[string]counts{}
	for pos, b := range blocks {
		file, _, _ := strings.Cut(pos, ":")
		pkg := path.Dir(file)
		c := pkgs[pkg]
		c.total += b.stmts
		if b.covered {
			c.covered += b.stmts
		}
		pkgs[pkg] = c
	}
	return mode, pkgs, nil
}
