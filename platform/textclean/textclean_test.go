// SPDX-License-Identifier: AGPL-3.0-or-later

package textclean

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The vectors of cleanUntrusted (web/src/lib/untrusted.ts), as internal/untrusted runs them.
func TestClean(t *testing.T) {
	long := strings.Repeat("ab", 300)
	tests := []struct{ in, want string }{
		{"", ""},
		{"Voice Assistant", "Voice Assistant"},
		{"  Küche\n\tLicht  ", "Küche Licht"},
		{"\u202egnalnegrom", "gnalnegrom"},
		{"a\u2066b\u2069c\u200bd\u00ade\ufefff", "abcdef"},
		{"x\u2028y\u2029z\u0085w", "x y z w"},
		{"Z\u0301\u0302\u0303\u0304o", "Z\u0301\u0302o"},
		{"e\u0301", "e\u0301"},
		{"\u3164\u115f\u1160\uffa0\u2800", ""},
		{"a\ufe0fb\U000E0100c\u180bd", "abcd"},
		{"x\u200b\u0301\u0302\u0303y", "x\u0301\u0302y"},
		{"bad\xffbyte", "bad�byte"},
		{"a \u00a0 \u3000 b", "a b"},
		{long, long[:499] + "…"},
	}
	for _, tc := range tests {
		if got := Clean(tc.in, 500); got != tc.want {
			t.Errorf("Clean(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := Clean(strings.Repeat("🚪", 10), 5); got != "🚪🚪🚪🚪…" || utf8.RuneCountInString(got) != 5 {
		t.Errorf("Clean cuts to %q", got)
	}
}
