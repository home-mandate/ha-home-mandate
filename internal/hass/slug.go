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
	"strconv"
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
//     without one (emoji drop out). NFKD sorts the combining marks of a run by their
//     class: a mark with a text of its own moves its text with it (slugMark);
//  3. HTML entities are decoded: named ones of HTML 4, then decimal, then hexadecimal,
//     each pass on the text the one before left (a decimal or hexadecimal pass with one
//     entity Python cannot decode decodes none);
//  4. NFKD and lower(), per code point from slugfold.gz for those an entity brought;
//  5. ' removed, then a comma between two digits removed;
//  6. every run of characters other than a-z, 0-9 and - becomes one separator, none at
//     either end, and the separator is _.
//
// Every name derives a service, exactly Home Assistant's. A name reaches Home-Mandate as
// Home Assistant has it: its JSON takes and gives no lone surrogates and no invalid UTF-8
// (orjson), so U+FFFD is the character itself. Everything here takes time and memory
// linear in the name's length but for sorting a run of marks (n log n): Home Assistant
// does not bound a name.

//go:embed slugtable.gz
var slugTableGz []byte

//go:embed slugfold.gz
var slugFoldGz []byte

// slugRange are the texts of the code points from lo.
type slugRange struct {
	lo    rune
	parts []string
}

// slugPart begins each part of a text of the table that is in parts:
// "\x01<combining class>:<text>"; alone it is a combining mark without a text.
const slugPart = "\x01"

// slugMark is a combining mark with a text, waiting for the end of its run.
type slugMark struct {
	class int
	text  string
}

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
		parts := strings.Split(string(rest[:n]), "\x00")
		for _, p := range parts {
			if _, err := partsOf(p); err != nil {
				return nil, err
			}
		}
		out = append(out, slugRange{lo: lo, parts: parts})
		data = rest[n:]
	}
	return out, nil
}

// partsOf are the parts of a text of the table that is in parts (slugPart), none for a
// mark without a text; class 0 ends a run.
func partsOf(text string) ([]slugMark, error) {
	if !strings.HasPrefix(text, slugPart) || text == slugPart {
		return nil, nil
	}
	var out []slugMark
	for p := range strings.SplitSeq(text[len(slugPart):], slugPart) {
		class, t, ok := strings.Cut(p, ":")
		n, err := strconv.ParseUint(class, 10, 8)
		if !ok || err != nil {
			return nil, errors.New("bad part")
		}
		out = append(out, slugMark{class: int(n), text: t})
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

// slugText is "mobile_app_" + name after steps 1 and 2.
func slugText(name string) string {
	var b strings.Builder
	var run []slugMark // the marks with a text since the last starter
	end := func() {
		slices.SortStableFunc(run, func(x, y slugMark) int { return x.class - y.class })
		for _, m := range run {
			b.WriteString(m.text)
		}
		run = run[:0]
	}
	for _, r := range notifyAppPrefix + name {
		t := string(r)
		if r == '\'' {
			t = "-"
		} else if r >= 0x80 {
			t = transliterate(r)
		}
		if !strings.HasPrefix(t, slugPart) || r < 0x80 {
			end()
			b.WriteString(t)
			continue
		}
		parts, _ := partsOf(t) // checked by readSlugTable
		for _, p := range parts {
			if p.class > 0 {
				run = append(run, p)
				continue
			}
			end()
			b.WriteString(p.text)
		}
	}
	end()
	return b.String()
}

// transliterate is the text of r after NFKD and text-unidecode, as the table has it.
func transliterate(r rune) string {
	ranges := slugRanges()
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].lo > r }) - 1
	if i >= 0 && int(r-ranges[i].lo) < len(ranges[i].parts) {
		return ranges[i].parts[r-ranges[i].lo]
	}
	// The table holds the whole BMP from U+0080, and beyond it every code point with a
	// decomposition and every combining mark; text-unidecode drops the rest.
	return ""
}

// serviceOfName is the notify service Home Assistant gives a device of the Companion App
// named name.
func serviceOfName(name string) string {
	return slugFinish(foldText(decodeEntities([]rune(slugText(name)))))
}

// decodeEntities is step 3: the named entities, then the decimal ones, then the
// hexadecimal ones, each pass over what the one before left.
func decodeEntities(text []rune) []rune {
	f := slugFolds()
	text = replaceEntities(text, "&", isAlnum, func(name string) (rune, bool, bool) {
		cp, ok := f.entities[name]
		return cp, ok, true
	})
	text = replaceEntities(text, "&#", isDecimal, func(digits string) (rune, bool, bool) {
		// Python's int() refuses more than 4300 digits, chr() a code point beyond
		// U+10FFFF: either aborts the whole pass.
		if len(digits) > 4300 {
			return 0, false, false
		}
		return codePoint(strings.TrimLeft(digits, "0"), 10, 7)
	})
	return replaceEntities(text, "&#x", isHex, func(digits string) (rune, bool, bool) {
		return codePoint(strings.TrimLeft(digits, "0"), 16, 6)
	})
}

func isDecimal(r rune) bool { return r >= '0' && r <= '9' }

func isHex(r rune) bool { return isDecimal(r) || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' }

func isAlnum(r rune) bool { return isDecimal(r) || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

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

// replaceEntities replaces every entity from left to right, without overlaps: open, at
// least one character in admits, and a semicolon, if decode takes the characters. If
// decode reports that the pass fails (Python raised), the text stays as it was. No
// character of a body is an ampersand, so each is looked at once.
func replaceEntities(text []rune, open string, in func(rune) bool, decode func(body string) (cp rune, ok, pass bool)) []rune {
	prefix := []rune(open)
	out := make([]rune, 0, len(text))
	for i := 0; i < len(text); i++ {
		if rest := text[i:]; len(rest) > len(prefix) && slices.Equal(rest[:len(prefix)], prefix) {
			from := i + len(prefix)
			end := from
			for end < len(text) && in(text[end]) {
				end++
			}
			if end > from && end < len(text) && text[end] == ';' {
				cp, ok, pass := decode(string(text[from:end]))
				if !pass {
					return text
				}
				if ok {
					out = append(out, cp)
					i = end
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
