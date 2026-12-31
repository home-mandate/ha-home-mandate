// SPDX-License-Identifier: AGPL-3.0-or-later

// Package untrusted cleans text that agents or Home Assistant entities chose, exactly as
// the UI does (web/src/lib/untrusted.ts and audit/filters.ts), and folds it for the
// search of the audit log. The UI cleans for display; the server cleans the same way
// where it compares, so that a search finds what the person sees. Shared test vectors
// live in web/src/lib/audit/search-vectors.json and are run by both test suites.
package untrusted

import (
	"strings"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform/textclean"
	"github.com/home-mandate/ha-home-mandate/platform/textfold"
)

const (
	// Max is the longest untrusted text in the UI (UNTRUSTED_MAX).
	Max = 500
	// SearchMax is the longest search text in characters after cleaning (SEARCH_MAX).
	SearchMax = 100
	// searchMaxBytes refuses huge input before any work; far above SearchMax anyway.
	searchMaxBytes = 2048
)

// IsNoncharacter reports whether r is a Unicode noncharacter, which I-JSON forbids (RFC 7493
// section 2.1, SPEC-v0 section 3.1 item 1).
func IsNoncharacter(r rune) bool {
	return r >= 0xfdd0 && r <= 0xfdef || r&0xfffe == 0xfffe
}

// Clean is cleanUntrusted (textclean.Clean).
func Clean(text string, max int) string { return textclean.Clean(text, max) }

// CleanSearch is cleanSearch: the search text with breaks as spaces, without hidden
// characters, whitespace runs joined and trimmed. It reports false for invalid UTF-8 and
// for text longer than SearchMax characters after cleaning.
func CleanSearch(text string) (string, bool) {
	if len(text) > searchMaxBytes || !utf8.ValidString(text) {
		return "", false
	}
	var b strings.Builder
	space := false
	for _, r := range text {
		if textclean.IsBreak(r) {
			r = ' '
		}
		if textclean.IsHidden(r) {
			continue
		}
		if textclean.IsSpace(r) {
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
	return out, utf8.RuneCountInString(out) <= SearchMax
}

// Fold makes text comparable for the search, ignoring case and accents (textfold.Fold):
// folding can only widen a match, never narrow it.
func Fold(text string) string {
	return textfold.Fold(text)
}
