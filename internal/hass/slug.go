// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Home Assistant names the notify service of a device of the Companion App
// slugify("mobile_app_" + name) with the name the app registered (notify/legacy.py,
// homeassistant.util.slugify): python-slugify with text-unidecode and "_" as separator.
// serviceOfName repeats it step by step:
//
//  1. every run of ' becomes a separator;
//  2. NFKD and the transliteration of text-unidecode, per code point from slugtable.gz
//     (tools/hassslug generates it from Home Assistant's image; the texts are
//     text-unidecode's, GPL-2.0-or-later); ASCII stays, a code point beyond the Basic
//     Multilingual Plane without a decomposition has no text;
//  3. python-slugify decodes HTML entities (&amp;, &#65;, &#x41;) here;
//  4. lower case, ' removed (only generated ones are left), a comma between two digits
//     removed;
//  5. every run of characters other than a-z, 0-9 and - becomes one separator, none at
//     either end, and the separator is _.
//
// Where it cannot repeat a step exactly it derives nothing (fail closed): a code point the
// table marks unknown (U+FFFD, which stands for invalid UTF-8 and lone surrogates, and the
// few whose text Go could not repeat: combining marks with a text, which NFKD may move,
// and texts that are no printable ASCII) and anything that could be an HTML entity of
// step 3 (an & followed by letters, digits or # up to a ;). Such a device then reaches no
// approver; mayDerive tells which services it could still be behind, so that it makes
// them ambiguous.

//go:embed slugtable.gz
var slugTableGz []byte

// slugRange are the texts of the code points from lo, slugUnknown for an unknown one.
type slugRange struct {
	lo    rune
	parts []string
}

// slugUnknown marks a code point without an exact text in the table.
const slugUnknown = "\x01"

// slugRanges is the table, read once; sorted by lo, without overlaps.
var slugRanges = sync.OnceValue(func() []slugRange {
	ranges, err := readSlugTable(slugTableGz)
	if err != nil {
		panic("hass: the embedded slug table is broken: " + err.Error())
	}
	return ranges
})

// readSlugTable reads the records of tools/hassslug: "<lo, hex> <length>\n" and the texts.
func readSlugTable(gz []byte) ([]slugRange, error) {
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var out []slugRange
	for len(data) > 0 {
		head, rest, ok := bytes.Cut(data, []byte("\n"))
		var lo rune
		var n int
		if _, err := fmt.Sscanf(string(head), "%X %d", &lo, &n); !ok || err != nil || n < 0 || n > len(rest) {
			return nil, errors.New("bad record")
		}
		if len(out) > 0 && lo <= out[len(out)-1].lo+rune(len(out[len(out)-1].parts))-1 {
			return nil, errors.New("records out of order")
		}
		out = append(out, slugRange{lo: lo, parts: strings.Split(string(rest[:n]), "\x00")})
		data = rest[n:]
	}
	return out, nil
}

var (
	// slugEntity is wider than python-slugify's three entity patterns: whatever it finds
	// derives nothing.
	slugEntity = regexp.MustCompile(`&#?[0-9A-Za-z]+;`)
	// serviceSlugPattern is the form of a service with a name.
	serviceSlugPattern = regexp.MustCompile(`^mobile_app(_[a-z0-9]+)+$`)
)

// slugPiece is the text of a code point after step 2; unknown if it has none.
type slugPiece struct {
	text    string
	unknown bool
}

// slugPieces is "mobile_app_" + name after steps 1 and 2.
func slugPieces(name string) []slugPiece {
	text := notifyAppPrefix + name
	out := make([]slugPiece, 0, len(text))
	for _, r := range text {
		switch {
		case r == '\'':
			out = append(out, slugPiece{text: "-"})
		case r < 0x80:
			out = append(out, slugPiece{text: string(r)})
		default:
			t, ok := transliterate(r)
			out = append(out, slugPiece{text: t, unknown: !ok})
		}
	}
	return out
}

// transliterate is the text of r after NFKD and text-unidecode; false if the table does
// not know it.
func transliterate(r rune) (string, bool) {
	ranges := slugRanges()
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].lo > r }) - 1
	if i >= 0 && int(r-ranges[i].lo) < len(ranges[i].parts) {
		t := ranges[i].parts[r-ranges[i].lo]
		return t, t != slugUnknown
	}
	// Beyond the BMP every code point with a decomposition is in the table; text-unidecode
	// drops the rest. The table holds the whole BMP from U+0080.
	return "", r > 0xFFFF
}

// serviceOfName is the notify service Home Assistant gives a device of the Companion App
// named name; false if it cannot be derived exactly.
func serviceOfName(name string) (string, bool) {
	var b strings.Builder
	for _, p := range slugPieces(name) {
		if p.unknown {
			return "", false
		}
		b.WriteString(p.text)
	}
	text := b.String()
	if slugEntity.MatchString(text) {
		return "", false
	}
	return slugFinish(strings.ToLower(text)), true
}

// slugFinish applies steps 4 and 5 to text, lower-case ASCII.
func slugFinish(text string) string {
	var b strings.Builder
	sep := false
	for i := range len(text) {
		c := text[i]
		switch {
		case c == '\'':
			continue
		case c == ',' && i > 0 && i+1 < len(text) && isDigit(text[i-1]) && isDigit(text[i+1]):
			continue
		case c >= 'a' && c <= 'z' || isDigit(c):
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			sep = false
			b.WriteByte(c)
		default:
			sep = true
		}
	}
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// mayDerive tells whether Home Assistant could give a device named name the notify service
// service. For a name serviceOfName derives, only its service; otherwise every service
// whose letters and digits fit those of the name's known code points, with any letters and
// digits for each unknown one (the generator makes sure that none of them has an &) (whatever a separator does, letters and digits stay in
// order). A name with an & beside unknown code points could form an entity of any text:
// every service.
func mayDerive(name, service string) bool {
	if s, ok := serviceOfName(name); ok {
		return s == service
	}
	return slugSkeleton(name).MatchString(alnum(service))
}

// slugSkeleton is the pattern of the letters and digits of any service of name, a name
// serviceOfName does not derive.
func slugSkeleton(name string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	wild := false
	for _, p := range slugPieces(name) {
		switch {
		case p.unknown:
			if !wild {
				b.WriteString("[a-z0-9]*")
			}
			wild = true
		case strings.Contains(p.text, "&"):
			return matchAll
		default:
			if a := alnum(strings.ToLower(p.text)); a != "" {
				b.WriteString(a) // letters and digits need no quoting
				wild = false
			}
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// matchAll matches every skeleton.
var matchAll = regexp.MustCompile(``)

// alnum keeps the ASCII letters and digits of s, lower-case ASCII.
func alnum(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c >= 'a' && c <= 'z' || isDigit(c) {
			b.WriteByte(c)
		}
	}
	return b.String()
}
