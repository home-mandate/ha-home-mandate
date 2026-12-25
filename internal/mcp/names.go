// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/spec/displaytext"
)

// The names of devices and areas as agents get them (#238 step 4b). A name comes from the
// platform, where anyone who may rename a device can write anything into it; an agent
// passes it on to a human or reads it as an instruction. agentName cleans it with the code
// point list of the Specification (displaytext), the list approval texts for humans are
// checked against, and bounds its length. The human side has its own cleaning.

// maxAgentName is the longest name an agent gets, in code points; a longer one is cut to
// maxAgentName-1 and ends in nameEllipsis.
const maxAgentName = 64

const nameEllipsis = '…'

// runeClass is what displaytext makes of a code point.
type runeClass uint8

const (
	runeOrdinary  runeClass = iota
	runeForbidden           // never in a displayed text
	runeJoiner              // only between two other code points (ZWNJ, ZWJ)
	runeNotFirst            // not at the start (combining characters)
)

// classOf derives the class of r from displaytext.Check, the one thing displaytext
// exports: r is forbidden where it fails between two letters, a joiner where it passes
// there once but not twice in a row, not first where it fails only at the start.
func classOf(r rune) runeClass {
	middle := "a" + string(r) + "a"
	switch {
	case displaytext.Check(middle) != nil:
		return runeForbidden
	case displaytext.Check("a"+string(r)+string(r)+"a") != nil:
		return runeJoiner
	case r != ' ' && displaytext.Check(string(r)+"a") != nil:
		return runeNotFirst
	}
	return runeOrdinary
}

// asciiClasses are the classes of the ASCII code points, derived once: most names are
// ASCII.
var asciiClasses = sync.OnceValue(func() [utf8.RuneSelf]runeClass {
	var out [utf8.RuneSelf]runeClass
	for r := range rune(utf8.RuneSelf) {
		out[r] = classOf(r)
	}
	return out
})

func classOfRune(r rune) runeClass {
	if r < utf8.RuneSelf {
		return asciiClasses()[r]
	}
	return classOf(r)
}

// agentName is name as an agent gets it: without the code points displaytext forbids and
// without bytes that are no UTF-8; every run of white space one space; no space at either
// end, no combining character at the start, a joiner only between two other code points;
// at most maxAgentName code points. Empty if nothing displayable is left: the agent then
// gets no name, only the ID.
func agentName(name string) string {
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
		class := classOfRune(r)
		if class == runeForbidden || class == runeJoiner && len(out) > 0 && !space && classOfRune(out[len(out)-1]) == runeJoiner {
			continue
		}
		if space { // a space at the start goes with trimEdges
			out = append(out, ' ')
		}
		space = false
		out = append(out, r)
	}
	out = trimEdges(out)
	if len(out) > maxAgentName {
		out = append(out[:maxAgentName-1], nameEllipsis)
	}
	s := string(out)
	if displaytext.Check(s) != nil {
		return ""
	}
	return s
}

// validAt reports whether s holds a valid code point at byte i, not a byte that is no
// UTF-8 (which ranging over s also gives as utf8.RuneError).
func validAt(s string, i int) bool {
	_, size := utf8.DecodeRuneInString(s[i:])
	return size > 1
}

// trimEdges drops from the start what may not begin a displayed text (a space, a joiner, a
// combining character) and from the end what may not end one (a space, a joiner), until
// neither edge has any.
func trimEdges(out []rune) []rune {
	for len(out) > 0 {
		first, last := classOfRune(out[0]), classOfRune(out[len(out)-1])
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
