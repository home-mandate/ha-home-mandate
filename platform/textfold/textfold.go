// SPDX-License-Identifier: AGPL-3.0-or-later

// Package textfold folds text for comparisons that ignore case and accents. The core
// uses it for the search of the audit log (internal/untrusted), adapters where their
// platform derives names from text, e.g. the notify service of Home Assistant's Companion
// App from a device's name. Standard library only, like the platform package.
package textfold

import (
	"strings"
	"unicode"
)

// Fold makes text comparable for the search, ignoring case and accents: letters are
// lowered, precomposed letters lose their marks (é and e+U+0301 both become e), all
// combining marks go, and ß, ẞ, ς, ſ, İ and ı fold to ss, ss, σ, s, i and i. Folding can
// only widen a match, never narrow it.
func Fold(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch r {
		case 'ß', 'ẞ':
			b.WriteString("ss")
			continue
		case 'ς':
			r = 'σ'
		case 'ſ':
			r = 's'
		case 'İ', 'ı':
			r = 'i'
		}
		if unicode.Is(unicode.M, r) {
			continue
		}
		if base, ok := baseLetters[r]; ok {
			b.WriteString(base)
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
