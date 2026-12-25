// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"sync/atomic"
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

// classBlockBits is the size of a block of code points whose classes are derived
// together, as a power of two.
const classBlockBits = 8

// classBlocks holds the classes of the code points, a block of 1<<classBlockBits at a time,
// each derived on first use: a name costs displaytext.Check calls only for blocks no
// name has touched before, never in proportion to its length, and all blocks together
// are about a mebibyte. A block two goroutines derive at once is the same either way.
var classBlocks [(utf8.MaxRune >> classBlockBits) + 1]atomic.Pointer[[1 << classBlockBits]runeClass]

// classOfRune is the class of r, from classBlocks.
func classOfRune(r rune) runeClass {
	if r < 0 || r > utf8.MaxRune {
		return runeForbidden
	}
	slot := &classBlocks[r>>classBlockBits]
	block := slot.Load()
	if block == nil {
		block = new([1 << classBlockBits]runeClass)
		first := r &^ (1<<classBlockBits - 1)
		for i := range block {
			block[i] = classOf(first + rune(i))
		}
		slot.Store(block)
	}
	return block[r&(1<<classBlockBits-1)]
}

// agentName is name as an agent gets it: without the code points displaytext forbids and
// without bytes that are no UTF-8; every run of white space one space; no space at either
// end, no combining character at the start, a joiner only between two other code points;
// at most maxAgentName code points. Empty if nothing displayable is left: the agent then
// gets no name, only the ID.
//
// It keeps no more than maxAgentName code points: what may not begin a name is dropped
// before the first one that may, and once a code point that may end a name would be the
// next beyond the limit, the name is cut for certain and the rest is not looked at. Its
// cost does not grow with the length of name beyond reading it once.
func agentName(name string) string {
	out := make([]rune, 0, maxAgentName)
	space, cut := false, false
	for i, r := range name {
		switch {
		case r == utf8.RuneError && !validAt(name, i):
			continue
		case unicode.IsSpace(r):
			space = true
			continue
		}
		class := classOfRune(r)
		switch {
		case class == runeForbidden:
			continue
		case len(out) == 0:
			// The start: a space, a joiner or a combining character would be trimmed.
			space = false
			if class == runeOrdinary {
				out = append(out, r)
			}
			continue
		case class == runeJoiner && !space && classOfRune(out[len(out)-1]) == runeJoiner:
			continue
		}
		if space && len(out) < maxAgentName {
			out = append(out, ' ')
		}
		space = false
		if len(out) == maxAgentName {
			// Beyond the limit: a joiner may yet be trimmed from the end, anything else
			// stays and makes the name too long.
			if class != runeJoiner {
				cut = true
				break
			}
			continue
		}
		out = append(out, r)
	}
	if cut {
		out = append(out[:maxAgentName-1], nameEllipsis)
	} else {
		out = trimEnd(out)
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

// trimEnd drops from the end what may not end a displayed text: a space, a joiner.
func trimEnd(out []rune) []rune {
	for len(out) > 0 && (out[len(out)-1] == ' ' || classOfRune(out[len(out)-1]) == runeJoiner) {
		out = out[:len(out)-1]
	}
	return out
}
