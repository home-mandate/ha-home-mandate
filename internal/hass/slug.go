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
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// Home Assistant names the notify service of a device of the Companion App
// slugify("mobile_app_" + name) with the name the app registered (notify/legacy.py,
// homeassistant.util.slugify): python-slugify with text-unidecode and "_" as separator.
// serviceOfName repeats it step by step:
//
//  1. every run of ' becomes a separator;
//  2. NFKD and the transliteration of text-unidecode, per code point from slugtable.gz
//     (tools/hassslug generates it from Home Assistant's image; the texts are
//     text-unidecode's, GPL-2.0-or-later, see NOTICE.text-unidecode); ASCII stays, a code
//     point beyond the Basic Multilingual Plane has the text of its decomposition, none
//     without one (emoji drop out);
//  3. HTML entities are decoded: named ones of HTML 4, then decimal, then hexadecimal,
//     each pass on the text the one before left (a decimal or hexadecimal pass with one
//     entity Python cannot decode decodes none);
//  4. NFKD and lower(), per code point from slugfold.gz for those an entity brought;
//  5. ' removed, then a comma between two digits removed;
//  6. every run of characters other than a-z, 0-9 and - becomes one separator, none at
//     either end, and the separator is _.
//
// Where it cannot repeat a step exactly it derives nothing (fail closed): a code point the
// table marks unknown (U+FFFD, which stands for invalid UTF-8 and lone surrogates, and the
// few whose text Go could not repeat: combining marks with a text, which NFKD may move,
// and texts that are no printable ASCII). Such a device then reaches no approver;
// mayBlock tells which services it could be behind, so that it makes them ambiguous.

//go:embed slugtable.gz
var slugTableGz []byte

//go:embed slugfold.gz
var slugFoldGz []byte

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

// serviceSlugPattern is the form of a service with a name.
var serviceSlugPattern = regexp.MustCompile(`^mobile_app(_[a-z0-9]+)+$`)

// slugFold is what python-slugify makes of the code points HTML entities bring.
type slugFold struct {
	entities map[string]rune // the names of HTML 4 it decodes
	texts    map[rune]string // a code point's text after NFKD and lower(), if not "-"
}

// slugFolds is slugfold.gz, read once.
var slugFolds = sync.OnceValue(func() slugFold {
	f, err := readSlugFold(slugFoldGz)
	if err != nil {
		panic("hass: the embedded slug fold is broken: " + err.Error())
	}
	return f
})

// readSlugFold reads the lines of tools/hassslug: "E <name> <hex>" and "F <hex> <text>".
func readSlugFold(gz []byte) (slugFold, error) {
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return slugFold{}, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return slugFold{}, err
	}
	f := slugFold{entities: map[string]rune{}, texts: map[rune]string{}}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		kind, rest, _ := strings.Cut(line, " ")
		a, b, ok := strings.Cut(rest, " ")
		var cp rune
		switch {
		case !ok || a == "" || b == "":
			return slugFold{}, errors.New("bad line")
		case kind == "E":
			if _, err := fmt.Sscanf(b, "%X", &cp); err != nil || cp > 0x10FFFF {
				return slugFold{}, errors.New("bad entity")
			}
			f.entities[a] = cp
		case kind == "F":
			if _, err := fmt.Sscanf(a, "%X", &cp); err != nil || cp < 0x80 || cp > 0x10FFFF || strings.Trim(b, "abcdefghijklmnopqrstuvwxyz0123456789,'-") != "" {
				return slugFold{}, errors.New("bad text")
			}
			f.texts[cp] = b
		default:
			return slugFold{}, errors.New("bad line")
		}
	}
	if len(f.entities) == 0 {
		return slugFold{}, errors.New("no entities")
	}
	return f, nil
}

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
	return slugFinish(foldText(decodeEntities([]rune(b.String())))), true
}

// decodeEntities is step 3: the named entities, then the decimal ones, then the
// hexadecimal ones, each pass over what the one before left.
func decodeEntities(text []rune) []rune {
	f := slugFolds()
	text = replaceEntities(text, func(body string) (rune, bool, bool) {
		cp, ok := f.entities[body]
		return cp, ok, true
	})
	text = replaceEntities(text, func(body string) (rune, bool, bool) {
		digits, ok := strings.CutPrefix(body, "#")
		if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
			return 0, false, true
		}
		// Python's int() refuses more than 4300 digits, chr() a code point beyond
		// U+10FFFF: either aborts the whole pass.
		if len(digits) > 4300 {
			return 0, false, false
		}
		return codePoint(strings.TrimLeft(digits, "0"), 10, 7)
	})
	return replaceEntities(text, func(body string) (rune, bool, bool) {
		digits, ok := strings.CutPrefix(body, "#x")
		if !ok || digits == "" || strings.Trim(digits, "0123456789abcdefABCDEF") != "" {
			return 0, false, true
		}
		return codePoint(strings.TrimLeft(digits, "0"), 16, 6)
	})
}

// codePoint is the code point of digits without leading zeros, as Python's chr(int())
// takes it: false and false if it is beyond U+10FFFF.
func codePoint(digits string, base, maxLen int) (rune, bool, bool) {
	if len(digits) > maxLen {
		return 0, false, false
	}
	var cp int64
	for _, c := range digits {
		d := int64(strings.IndexRune("0123456789abcdef", unicode.ToLower(c)))
		cp = cp*int64(base) + d
	}
	if cp > 0x10FFFF {
		return 0, false, false
	}
	return rune(cp), true, true
}

// replaceEntities replaces every &<body>; from left to right, without overlaps, whose
// body decode takes. If decode reports that the pass fails (Python raised), the text
// stays as it was.
func replaceEntities(text []rune, decode func(body string) (cp rune, ok, pass bool)) []rune {
	out := make([]rune, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '&' {
			if end := slices.Index(text[i+1:], ';'); end > 0 {
				cp, ok, pass := decode(string(text[i+1 : i+1+end]))
				if !pass {
					return text
				}
				if ok {
					out = append(out, cp)
					i += end + 1
					continue
				}
			}
		}
		out = append(out, text[i])
	}
	return out
}

// foldText is step 4: ASCII in lower case, every other code point its text after NFKD
// and lower(), a separator if it has none of its own.
func foldText(text []rune) string {
	texts := slugFolds().texts
	var b strings.Builder
	for _, r := range text {
		switch {
		case r < 0x80:
			b.WriteByte(byte(unicode.ToLower(r)))
		case texts[r] != "":
			b.WriteString(texts[r])
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// slugFinish applies steps 5 and 6 to text, lower-case ASCII.
func slugFinish(text string) string {
	text = strings.ReplaceAll(text, "'", "")
	var b strings.Builder
	sep := false
	for i := range len(text) {
		c := text[i]
		switch {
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
// digits for each unknown one (the generator makes sure that none of them has an &):
// whatever a separator does, letters and digits stay in order. A name with an & beside
// unknown code points could form an entity of any text: every service.
func mayDerive(name, service string) bool {
	if s, ok := serviceOfName(name); ok {
		return s == service
	}
	return slugSkeleton(name).pattern.MatchString(alnum(service))
}

// mayBlock tells whether a phone named name, whose service cannot be derived, is to make
// service ambiguous: only if its name tells letters or digits of its own (beyond the
// prefix) and no entity can make up any text. Such a name has no phone's trust either way:
// it reaches nobody itself.
func mayBlock(name, service string) bool {
	if _, ok := serviceOfName(name); ok {
		return false
	}
	sk := slugSkeleton(name)
	return sk.distinct && sk.pattern.MatchString(alnum(service))
}

// skeleton is the pattern of the letters and digits of any service of a name that
// serviceOfName does not derive; distinct if it tells some of its own.
type skeleton struct {
	pattern  *regexp.Regexp
	distinct bool
}

// slugSkeleton is the skeleton of name.
func slugSkeleton(name string) skeleton {
	var b strings.Builder
	b.WriteString("^")
	wild := false
	known := ""
	for _, p := range slugPieces(name) {
		switch {
		case p.unknown:
			if !wild {
				b.WriteString("[a-z0-9]*")
			}
			wild = true
		case strings.Contains(p.text, "&"):
			return skeleton{pattern: matchAll}
		default:
			if a := alnum(strings.ToLower(p.text)); a != "" {
				b.WriteString(a) // letters and digits need no quoting
				known += a
				wild = false
			}
		}
	}
	b.WriteString("$")
	return skeleton{pattern: regexp.MustCompile(b.String()), distinct: len(known) > len(alnum(notifyAppPrefix))}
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
