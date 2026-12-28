// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// Home Assistant 2026.9.4 names the notify service of a device of the Companion App
// slugify("mobile_app_" + name). The services below are what it derives, taken from its
// image (tools/hassslug); a name Home-Mandate cannot derive exactly gives none, and then
// its possible services must include Home Assistant's.
func TestServiceOfNameAsHomeAssistant(t *testing.T) {
	for _, tc := range []struct {
		name, service string
		known         bool
	}{
		{"Pixel 9", "mobile_app_pixel_9", true},
		{"iPhone von Markus", "mobile_app_iphone_von_markus", true},
		{"Küchen-iPad", "mobile_app_kuchen_ipad", true},
		{"Markus’s iPhone", "mobile_app_markuss_iphone", true},  // a generated apostrophe goes
		{"Markus's iPhone", "mobile_app_markus_s_iphone", true}, // a typed one separates
		{"Ærø ß Œuvre", "mobile_app_aero_ss_oeuvre", true},
		{"İstanbul", "mobile_app_istanbul", true},
		{"Zoë", "mobile_app_zoe", true},
		{"Zoe\u0308", "mobile_app_zoe", true}, // decomposed
		{"Łódź Đorđe Þór", "mobile_app_lodz_dorde_thor", true},
		{"ﬁne", "mobile_app_fine", true},
		{"Ｆｕｌｌ", "mobile_app_full", true},
		{"Ⅻ", "mobile_app_xii", true},
		{"1,5 Pixel", "mobile_app_15_pixel", true},
		{"a,b 1,,5", "mobile_app_a_b_1_5", true},
		{"Pixel 📱", "mobile_app_pixel", true},
		{"❤️ Phone", "mobile_app_phone", true},
		{"🇩🇪 Handy", "mobile_app_handy", true},
		{"𝐁𝐨𝐥𝐝", "mobile_app_bold", true},
		{"x__y--z", "mobile_app_x_y_z", true},
		{"  --Tab\tNew\nLine--  ", "mobile_app_tab_new_line", true},
		{"UPPER", "mobile_app_upper", true},
		{"„Gänsefüßchen“", "mobile_app_gansefusschen", true},
		{"Tom & Jerry", "mobile_app_tom_jerry", true},
		{"", "mobile_app", true},
		{"🙂", "mobile_app", true},
		// Generated quotes go before the comma between digits is looked at.
		{"Pixel 1\u2019,0", "mobile_app_pixel_10", true},
		{"Pixel 1,\u20180", "mobile_app_pixel_10", true},
		{"Pixel 1\u2019\u2019,0", "mobile_app_pixel_10", true},
		{"1\u2018,\u20192", "mobile_app_12", true},
		// HTML entities, decoded as python-slugify does: named, then decimal, then hex.
		{"Tom &amp; Jerry", "mobile_app_tom_jerry", true},
		{"&#65;bc", "mobile_app_abc", true},
		{"caf&eacute;s", "mobile_app_cafe_s", true},
		{"Jürgen&apos;s", "mobile_app_jurgen_apos_s", true}, // &apos; is no entity of HTML 4
		{"&amp;#65;x", "mobile_app_ax", true},
		{"&#38;#x41;y", "mobile_app_ay", true},
		{"&#x26;amp;", "mobile_app_amp", true},
		{"&#99999999;x &#65;", "mobile_app_99999999_x_65", true}, // one too large: none decoded
		{"&#304;x", "mobile_app_i_x", true},
		{"&Eacute;cole", "mobile_app_e_cole", true},
		{"&#xFF21;b", "mobile_app_ab", true},
		{"1&#39;,0", "mobile_app_10", true},
		{"&notin;x", "mobile_app_x", true},
		{"&#0;z", "mobile_app_z", true},
		{"&#x10FFFF;q", "mobile_app_q", true},
		{"&#xD800;w", "mobile_app_w", true},
		{"a&#44;5 1&#44;5", "mobile_app_a_5_15", true},
		{"&sup2;&frac12;", "mobile_app_21_2", true},
		{"&#8490;", "mobile_app_k", true},
		{"&#X41;", "mobile_app_x41", true},
		{"&#0000065;", "mobile_app_a", true},
		{"&#" + strings.Repeat("0", 4301) + "65;r &#66;", "mobile_app_" + strings.Repeat("0", 4301) + "65_r_66", true}, // too many digits: none decoded
		{"&Sigma;&#931;a", "mobile_app_a", true},
		{"&lt;b&gt;", "mobile_app_b", true},
		// Other scripts, as text-unidecode has them.
		{"张三的iPhone", "mobile_app_zhang_san_de_iphone", true},
		{"Ελένη", "mobile_app_elene", true},
		{"Михаил", "mobile_app_mikhail", true},
		{"한국", "mobile_app_hangug", true},
		// What Go cannot tell apart: fail closed.
		{"\ufffd", "mobile_app", false},
	} {
		got, ok := serviceOfName(tc.name)
		if ok != tc.known || ok && got != tc.service {
			t.Errorf("serviceOfName(%q) = %q, %v; want %q, %v", tc.name, got, ok, tc.service, tc.known)
		}
		if !ok && !mayDerive(tc.name, tc.service) {
			t.Errorf("mayDerive(%q, %q) = false: Home Assistant derives it", tc.name, tc.service)
		}
	}
}

// The corpus holds names drawn at random from every kind of character the derivation
// treats, with Home Assistant's services (tools/hassslug). Every name Home-Mandate derives
// gives Home Assistant's service; for every other one, Home Assistant's is among the
// possible ones. Most names must be derived.
func TestServiceOfNameCorpus(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "slugify_corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus [][2]string
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatal(err)
	}
	known := 0
	for _, c := range corpus {
		name, want := c[0], c[1]
		if !utf8.ValidString(name) {
			t.Fatalf("corpus name %q is no UTF-8", name)
		}
		got, ok := serviceOfName(name)
		switch {
		case ok && got != want:
			t.Errorf("serviceOfName(%q) = %q, Home Assistant derives %q", name, got, want)
		case ok:
			known++
		case !mayDerive(name, want):
			t.Errorf("mayDerive(%q, %q) = false: Home Assistant derives it", name, want)
		}
	}
	if len(corpus) < 1000 || known < len(corpus)/2 {
		t.Errorf("%d of %d names derived", known, len(corpus))
	}
}

// A name that derives no service may still be behind a service: only one that it cannot
// be is ruled out, and one with an ampersand rules out none.
func TestMayDerive(t *testing.T) {
	for _, tc := range []struct {
		name, service string
		may           bool
	}{
		{"\ufffd Pixel", "mobile_app_zhang_san_pixel", true},
		{"\ufffd Pixel", "mobile_app_pixel", true}, // it may have no text
		{"\ufffd Pixel", "mobile_app_pixel_9", false},
		{"\ufffd Pixel", "mobile_app_iphone", false},
		{"Pixel \ufffd", "mobile_app_pixel_zhang", true},
		{"Pixel \ufffd", "mobile_app_9_pixel", false},
		{"A&\ufffd;", "mobile_app_anything_at_all", true},
		{"Tom &amp; Jerry", "mobile_app_tom_jerry", true}, // derived now
		{"Tom &amp; Jerry", "mobile_app_anything_at_all", false},
		{"Pixel 9", "mobile_app_pixel_9", true}, // a derived name: only its service
		{"Pixel 9", "mobile_app_pixel", false},
	} {
		if got := mayDerive(tc.name, tc.service); got != tc.may {
			t.Errorf("mayDerive(%q, %q) = %v, want %v", tc.name, tc.service, got, tc.may)
		}
	}
}

// A phone whose name derives no service blocks only the services its name tells enough
// of: never every service, and not those of a name without letters or digits of its own.
func TestMayBlock(t *testing.T) {
	for _, tc := range []struct {
		name, service string
		blocks        bool
	}{
		{"\ufffd Pixel", "mobile_app_zhang_san_pixel", true},
		{"\ufffd Pixel", "mobile_app_pixel", true},
		{"\ufffd Pixel", "mobile_app_pixel_9", false},
		{"\ufffd", "mobile_app_pixel_9", false},       // nothing of its own
		{"\ufffd \ufffd", "mobile_app_iphone", false}, // nothing of its own
		{"- \ufffd -", "mobile_app_iphone", false},
		{"A&\ufffd;", "mobile_app_anything_at_all", false}, // could be any entity: blocks none
		{"A&\ufffd;", "mobile_app_a", false},
		{"Pixel 9", "mobile_app_pixel_9", false}, // derived: it has its service, it blocks none
	} {
		if got := mayBlock(tc.name, tc.service); got != tc.blocks {
			t.Errorf("mayBlock(%q, %q) = %v, want %v", tc.name, tc.service, got, tc.blocks)
		}
	}
}

// The table holds the whole BMP from U+0080, sorted, and every text is printable ASCII
// or the mark of an unknown code point; a broken table is refused.
func TestSlugTable(t *testing.T) {
	ranges := slugRanges()
	if ranges[0].lo != 0x80 || len(ranges[0].parts) != 0x10000-0x80 {
		t.Fatalf("first range %U with %d", ranges[0].lo, len(ranges[0].parts))
	}
	unknown := 0
	for _, r := range ranges {
		for j, p := range r.parts {
			if p == slugUnknown {
				unknown++
				continue
			}
			for k := range len(p) {
				if p[k] < 0x20 || p[k] > 0x7E {
					t.Errorf("%U: text %q", r.lo+rune(j), p)
				}
			}
		}
	}
	if unknown > 3000 { // the surrogates, U+FFFD and a few hundred more
		t.Errorf("%d unknown code points", unknown)
	}
	for _, broken := range [][]byte{nil, []byte("no gzip"), gz(t, "80 5\nab"), gz(t, "zz 1\na"), gz(t, "80 1\na90 1\nb85 1\nc"), gz(t, "80 -1\n")} {
		if _, err := readSlugTable(broken); err == nil {
			t.Errorf("readSlugTable(%q) = nil", broken)
		}
	}
	if got, err := readSlugTable(gz(t, "80 3\na\x00b90 1\nc")); err != nil || len(got) != 2 || len(got[0].parts) != 2 || got[1].lo != 0x90 {
		t.Errorf("readSlugTable = %+v, %v", got, err)
	}
}

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func FuzzServiceOfName(f *testing.F) {
	for _, s := range []string{"Pixel 9", "Markus’s iPhone", "张三", "&amp;", "a,5", "\xff", "e\u0301"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		service, ok := serviceOfName(name)
		if !ok {
			if service != "" {
				t.Fatalf("no service but %q", service)
			}
			return
		}
		// A derived service is Home Assistant's form: mobile_app, then letters, digits and
		// single underscores, never one at the end; and it is its own only possible one.
		if service != "mobile_app" && !serviceSlugPattern.MatchString(service) {
			t.Fatalf("serviceOfName(%q) = %q", name, service)
		}
		if !mayDerive(name, service) {
			t.Fatalf("mayDerive(%q, %q) = false", name, service)
		}
	})
}

// The fold holds the 252 entity names of HTML 4 and the texts of code points entities may
// bring; a broken one is refused.
func TestSlugFold(t *testing.T) {
	f := slugFolds()
	if len(f.entities) != 252 || f.entities["amp"] != '&' || f.texts[0x212A] != "k" || f.texts[0x130] != "i-" {
		t.Fatalf("fold: %d entities, amp %q, K %q", len(f.entities), f.entities["amp"], f.texts[0x212A])
	}
	for _, broken := range [][]byte{nil, gz(t, "X a 1\n"), gz(t, "E amp\n"), gz(t, "E amp ZZ\n"), gz(t, "E amp 110000\n"),
		gz(t, "E amp 26\nF 41 a\n"), gz(t, "E amp 26\nF 80 A\n"), gz(t, "F 80 a\n")} {
		if _, err := readSlugFold(broken); err == nil {
			t.Errorf("readSlugFold(%q) = nil", broken)
		}
	}
}
