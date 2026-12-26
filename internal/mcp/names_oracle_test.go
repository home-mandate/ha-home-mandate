// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/spec/displaytext"
)

// The oracle of agentName: the cleaning as the first version of #238 step 4b made it,
// which collected every code point of the name and derived the class of each from
// displaytext.Check anew. agentName stops early and keeps the classes; it must give the
// same name for every input.

func oracleAgentName(name string) string {
	var out []rune
	space := false
	for i, r := range name {
		switch {
		case r == utf8.RuneError && !validAt(name, i):
			continue
		case unicode.IsSpace(r):
			space = true
			continue
		}
		class := classOf(r)
		if class == runeForbidden || class == runeJoiner && len(out) > 0 && !space && classOf(out[len(out)-1]) == runeJoiner {
			continue
		}
		if space {
			out = append(out, ' ')
		}
		space = false
		out = append(out, r)
	}
	out = oracleTrimEdges(out)
	if len(out) > maxAgentName {
		out = append(out[:maxAgentName-1], nameEllipsis)
	}
	s := string(out)
	if displaytext.Check(s) != nil {
		return ""
	}
	return s
}

func oracleTrimEdges(out []rune) []rune {
	for len(out) > 0 {
		first, last := classOf(out[0]), classOf(out[len(out)-1])
		switch {
		case out[0] == ' ' || first == runeJoiner || first == runeNotFirst:
			out = out[1:]
		case out[len(out)-1] == ' ' || last == runeJoiner:
			out = out[:len(out)-1]
		default:
			return slices.Clip(out)
		}
	}
	return out
}

// Names around the limit and the edges, where stopping early could part from the oracle.
var oracleNames = []string{
	strings.Repeat("a", maxAgentName-1) + "\u200d" + "b",
	strings.Repeat("a", maxAgentName-1) + " b",
	strings.Repeat("a", maxAgentName) + " ",
	strings.Repeat("a", maxAgentName) + " \u200d \u200d \u200d",
	strings.Repeat("a", maxAgentName) + " \u200d \u200d b",
	strings.Repeat("a", maxAgentName-2) + " \u200d \u200d b",
	strings.Repeat("a", maxAgentName-1) + "\u0301\u0301",
	strings.Repeat("a", maxAgentName) + "\u0301",
	strings.Repeat("\u0301", 100) + strings.Repeat("a", maxAgentName+1),
	strings.Repeat(" \u200d", 100) + "a",
	strings.Repeat("a\u200d", maxAgentName),
	strings.Repeat("a\u200d\u200d", maxAgentName),
	strings.Repeat("\u202e", 200) + strings.Repeat("ä", maxAgentName+1),
	"\u200d \u0301 a",
}

// FuzzAgentNameOracle wants agentName to give what the oracle gives, for any name.
func FuzzAgentNameOracle(f *testing.F) {
	for _, s := range oracleNames {
		f.Add(s)
	}
	f.Add("Kitchen light")
	f.Add(strings.Repeat("ä", 70))
	f.Fuzz(func(t *testing.T, in string) {
		if got, want := agentName(in), oracleAgentName(in); got != want {
			t.Fatalf("agentName(%q) = %q, oracle %q", in, got, want)
		}
	})
}

// The names of the table and of the fuzz targets' seeds give what the oracle gives.
func TestAgentNameAsTheOracle(t *testing.T) {
	for _, in := range append(slices.Clone(oracleNames), "Kitchen light", " \u0301Lamp", "a\u200d\u202e\u200db", "Kü\xffche") {
		if got, want := agentName(in), oracleAgentName(in); got != want {
			t.Errorf("agentName(%q) = %q, oracle %q", in, got, want)
		}
	}
}

// longNames are names of a mebibyte, of what costs most: code points beyond ASCII that
// are kept, forbidden ones that are skipped, and joiners between spaces that are trimmed.
func longNames() map[string]string {
	const size = 1 << 20
	return map[string]string{
		"CJK":                  strings.Repeat("漢字", size/6),
		"forbidden":            strings.Repeat("\u202e\u200b", size/6) + "Lamp",
		"joiners and spaces":   "Lamp" + strings.Repeat(" \u200d", size/4),
		"distinct code points": distinctCodePoints(size),
	}
}

// distinctCodePoints is a name of about size bytes, each code point another, from every
// block beyond ASCII.
func distinctCodePoints(size int) string {
	var b strings.Builder
	for r := rune(0x80); b.Len() < size && r <= utf8.MaxRune; r++ {
		if utf8.ValidRune(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// A name of a mebibyte costs agentName no memory in proportion to its length: a few
// allocations, the name it gives, once the classes of its code points are known. It gives
// what the oracle gives.
func TestAgentNameOfAMebibyte(t *testing.T) {
	for what, name := range longNames() {
		want := oracleAgentName(name)
		if got := agentName(name); got != want {
			t.Errorf("%s: agentName = %q, oracle %q", what, got, want)
		}
		if allocs := testing.AllocsPerRun(5, func() { agentName(name) }); allocs > 2 {
			t.Errorf("%s: %v allocations", what, allocs)
		}
	}
}

func BenchmarkAgentNameOfAMebibyte(b *testing.B) {
	for what, name := range longNames() {
		b.Run(what, func(b *testing.B) {
			b.SetBytes(int64(len(name)))
			b.ReportAllocs()
			for b.Loop() {
				agentName(name)
			}
		})
	}
}
