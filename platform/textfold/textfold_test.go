// SPDX-License-Identifier: AGPL-3.0-or-later

package textfold

import "testing"

func TestFold(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"Küche":           "kuche",
		"Ku\u0308che":     "kuche", // combining mark
		"Straße":          "strasse",
		"GROẞ":            "gross",
		"İstanbul ı":      "istanbul i",
		"ſ":               "s",
		"ΟΔΟΣ ς":          "οδοσ σ",
		"Ёлка":            "елка",
		"Markus' iPhone":  "markus' iphone",
		"\u212a":          "k", // Kelvin sign lowers to k
		"Pixel 9 (Anna)!": "pixel 9 (anna)!",
	} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}
