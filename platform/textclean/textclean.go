// SPDX-License-Identifier: AGPL-3.0-or-later

// Package textclean makes text somebody else chose fit for a person or a log: nothing
// hidden, nothing that breaks the line, cut to a length. The core and the adapters use it
// alike, and the UI does the same (web/src/lib/untrusted.ts).
package textclean

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// IsBreak reports the characters that become one space before anything else (JavaScript: [\r\n\t\u0085\u2028\u2029]).
func IsBreak(r rune) bool {
	switch r {
	case '\r', '\n', '\t', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// IsSpace is JavaScript's \s after controls and format characters are gone, plus the line
// and paragraph separators: the characters that are joined into one space.
func IsSpace(r rune) bool {
	switch {
	case r == ' ', r == '\u00a0', r == '\u1680', r >= '\u2000' && r <= '\u200a', r == '\u2028', r == '\u2029',
		r == '\u202f', r == '\u205f', r == '\u3000', r == '\t', r == '\n', r == '\v', r == '\f', r == '\r', r == '\ufeff':
		return true
	}
	return false
}

// IsHidden are controls (incl. C1) and format characters: bidi marks, overrides,
// isolates, zero-width characters, the soft hyphen, the BOM.
func IsHidden(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf)
}

// IsBlank are letters that render blank (Hangul fillers, braille blank) and variation
// selectors: they make a name look empty or different without being Cc or Cf.
func IsBlank(r rune) bool {
	switch {
	case r == '\u115f', r == '\u1160', r == '\u3164', r == '\uffa0', r == '\u2800',
		r >= '\u180b' && r <= '\u180f', r >= '\ufe00' && r <= '\ufe0f', r >= 0xe0100 && r <= 0xe01ef:
		return true
	}
	return false
}

// Clean cleans text: breaks become spaces, hidden and blank characters go, at most
// two combining marks stay on a character, whitespace runs become one space, and the
// text is cut to max characters with an ellipsis. Invalid UTF-8 becomes U+FFFD.
func Clean(text string, max int) string {
	var b strings.Builder
	marks, space := 0, false
	for _, r := range strings.ToValidUTF8(text, "�") {
		if IsBreak(r) {
			r = ' '
		}
		if IsHidden(r) || IsBlank(r) {
			continue
		}
		if unicode.Is(unicode.M, r) {
			if marks++; marks > 2 {
				continue
			}
		} else {
			marks = 0
		}
		if IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := b.String()
	if utf8.RuneCountInString(out) <= max {
		return out
	}
	return string([]rune(out)[:max-1]) + "…"
}
