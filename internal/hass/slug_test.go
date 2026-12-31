// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Home Assistant 2026.9.4 names the notify service of a device of the Companion App
// slugify("mobile_app_" + name). The services below are what it derives, taken from its
// image (tools/hassslug).
func TestServiceOfNameAsHomeAssistant(t *testing.T) {
	for _, tc := range []struct {
		name, service string
	}{
		{"Pixel 9", "mobile_app_pixel_9"},
		{"iPhone von Markus", "mobile_app_iphone_von_markus"},
		{"Küchen-iPad", "mobile_app_kuchen_ipad"},
		{"Markus’s iPhone", "mobile_app_markuss_iphone"},  // a generated apostrophe goes
		{"Markus's iPhone", "mobile_app_markus_s_iphone"}, // a typed one separates
		{"Ærø ß Œuvre", "mobile_app_aero_ss_oeuvre"},
		{"İstanbul", "mobile_app_istanbul"},
		{"Zoë", "mobile_app_zoe"},
		{"Zoe\u0308", "mobile_app_zoe"}, // decomposed
		{"Łódź Đorđe Þór", "mobile_app_lodz_dorde_thor"},
		{"ﬁne", "mobile_app_fine"},
		{"Ｆｕｌｌ", "mobile_app_full"},
		{"Ⅻ", "mobile_app_xii"},
		{"1,5 Pixel", "mobile_app_15_pixel"},
		{"a,b 1,,5", "mobile_app_a_b_1_5"},
		{"Pixel 📱", "mobile_app_pixel"},
		{"❤️ Phone", "mobile_app_phone"},
		{"🇩🇪 Handy", "mobile_app_handy"},
		{"𝐁𝐨𝐥𝐝", "mobile_app_bold"},
		{"x__y--z", "mobile_app_x_y_z"},
		{"  --Tab\tNew\nLine--  ", "mobile_app_tab_new_line"},
		{"UPPER", "mobile_app_upper"},
		{"„Gänsefüßchen“", "mobile_app_gansefusschen"},
		{"Tom & Jerry", "mobile_app_tom_jerry"},
		{"", "mobile_app"},
		{"🙂", "mobile_app"},
		// Generated quotes go before the comma between digits is looked at.
		{"Pixel 1\u2019,0", "mobile_app_pixel_10"},
		{"Pixel 1,\u20180", "mobile_app_pixel_10"},
		{"Pixel 1\u2019\u2019,0", "mobile_app_pixel_10"},
		{"1\u2018,\u20192", "mobile_app_12"},
		// HTML entities, decoded as python-slugify does: named, then decimal, then hex.
		{"Tom &amp; Jerry", "mobile_app_tom_jerry"},
		{"&#65;bc", "mobile_app_abc"},
		{"caf&eacute;s", "mobile_app_cafe_s"},
		{"Jürgen&apos;s", "mobile_app_jurgen_apos_s"}, // &apos; is no entity of HTML 4
		{"&amp;#65;x", "mobile_app_ax"},
		{"&#38;#x41;y", "mobile_app_ay"},
		{"&#x26;amp;", "mobile_app_amp"},
		{"&#99999999;x &#65;", "mobile_app_99999999_x_65"}, // one too large: none decoded
		{"&#304;x", "mobile_app_i_x"},
		{"&Eacute;cole", "mobile_app_e_cole"},
		{"&#xFF21;b", "mobile_app_ab"},
		{"1&#39;,0", "mobile_app_10"},
		{"&notin;x", "mobile_app_x"},
		{"&#0;z", "mobile_app_z"},
		{"&#x10FFFF;q", "mobile_app_q"},
		{"&#xD800;w", "mobile_app_w"},
		{"a&#44;5 1&#44;5", "mobile_app_a_5_15"},
		{"&sup2;&frac12;", "mobile_app_21_2"},
		{"&#8490;", "mobile_app_k"},
		{"&#X41;", "mobile_app_x41"},
		{"&#0000065;", "mobile_app_a"},
		{"&#" + strings.Repeat("0", 4301) + "65;r &#66;", "mobile_app_" + strings.Repeat("0", 4301) + "65_r_66"}, // too many digits: none decoded
		{"&Sigma;&#931;a", "mobile_app_a"},
		{"&lt;b&gt;", "mobile_app_b"},
		// Other scripts, as text-unidecode has them.
		{"张三的iPhone", "mobile_app_zhang_san_de_iphone"},
		{"Ελένη", "mobile_app_elene"},
		{"Михаил", "mobile_app_mikhail"},
		{"한국", "mobile_app_hangug"},
		// Combining marks with a text of their own, sorted by NFKD.
		{"\u036d\u0365\u036b", "mobile_app_tim"},
		{"\u05b8\u05b4\u05b1", "mobile_app_eia"},
		{"\u05b8\u200d\u05b4", "mobile_app_ai"},     // a character that ends the run
		{"\u05b8\u0301\u05b4", "mobile_app_ia"},     // one that does not
		{"\u05b8\U0001e8d0\u05b4", "mobile_app_ia"}, // nor does a mark beyond the BMP
		{"\u05b8\U0001f4f1\u05b4", "mobile_app_ai"}, // an emoji does
		// Characters that separate or drop out.
		{"\ufffd", "mobile_app"},
		{"a\ufffdb", "mobile_app_ab"},
		{"\ufffde\ufffd", "mobile_app_e"},
		{"a\u2028b\u2029c", "mobile_app_a_b_c"},
		{"Pixel 9 &\u2028", "mobile_app_pixel_9"},
		{"&\ufffdamp;x", "mobile_app_x"},
		{"a\x00b\x01c\x7f", "mobile_app_a_b_c"},
	} {
		if got := serviceOfName(tc.name); got != tc.service {
			t.Errorf("serviceOfName(%q) = %q; want %q", tc.name, got, tc.service)
		}
	}
}

// The corpus holds names drawn at random from every kind of character the derivation
// treats, the second half from combining marks, ampersands and separators next to each
// other, with Home Assistant's services (tools/hassslug): Home-Mandate derives the same.
func TestServiceOfNameCorpus(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "slugify_corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus [][2]string
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatal(err)
	}
	for _, c := range corpus {
		name, want := c[0], c[1]
		if !utf8.ValidString(name) {
			t.Fatalf("corpus name %q is no UTF-8", name)
		}
		if got := serviceOfName(name); got != want {
			t.Errorf("serviceOfName(%q) = %q, Home Assistant derives %q", name, got, want)
		}
	}
	if len(corpus) != 3000 {
		t.Errorf("%d names", len(corpus))
	}
}

// A long name takes time linear in its length, whatever it is made of: Home Assistant
// does not bound a name. The budget is generous; a quadratic step takes minutes.
func TestServiceOfALongName(t *testing.T) {
	const size = 400_000
	for name, s := range map[string]string{
		"ampersands, one semicolon": strings.Repeat("&", size) + ";",
		"open decimals":             strings.Repeat("&#1", size/3) + ";",
		"one long decimal":          "&#" + strings.Repeat("1", size) + ";",
		"one long name":             "&" + strings.Repeat("a", size) + ";",
		"open hexadecimals":         strings.Repeat("&#xa", size/4) + ";",
		"marks":                     strings.Repeat("\u05b8\u05b1\u0363", size/6),
		"separators":                strings.Repeat("a\ufffd,1", size/6),
		"entities":                  strings.Repeat("&#38;#65;", size/9),
	} {
		start := time.Now()
		v := newPhoneView(phoneReading{devices: []Device{app(Device{ID: "a", Name: s}), app(Device{ID: "b", Name: "Pixel 9"})},
			services: []string{"mobile_app_pixel_9"}})
		if st := v.status(bound("mobile_app_pixel_9", "b")); st.State != platform.ChannelOK {
			t.Errorf("%s: %+v", name, st)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: %s", name, d)
		}
	}
}

// The table holds the whole BMP from U+0080, sorted, and every text is ASCII a name may
// have, in parts for combining marks; a broken table is refused.
func TestSlugTable(t *testing.T) {
	ranges := slugRanges()
	if ranges[0].lo != 0x80 || len(ranges[0].parts) != 0x10000-0x80 {
		t.Fatalf("first range %U with %d", ranges[0].lo, len(ranges[0].parts))
	}
	inParts := 0
	for i, r := range ranges {
		// The first code point after a range is none of it.
		after := r.lo + rune(len(r.parts))
		if got := transliterate(after); got != "" && (i+1 == len(ranges) || ranges[i+1].lo != after) {
			t.Errorf("%U after a range: %q", after, got)
		}
		for j, p := range r.parts {
			if strings.HasPrefix(p, slugPart) {
				inParts++
				if parts, err := partsOf(p); err != nil || p != slugPart && len(parts) == 0 {
					t.Errorf("%U: parts %q: %v", r.lo+rune(j), p, err)
				}
				continue
			}
			for k := range len(p) {
				if (p[k] < 0x20 || p[k] > 0x7E) && p[k] != '\n' {
					t.Errorf("%U: text %q", r.lo+rune(j), p)
				}
			}
		}
	}
	if inParts < 1000 || inParts > 1200 {
		t.Errorf("%d code points in parts", inParts)
	}
	for _, broken := range [][]byte{nil, []byte("no gzip"), gz(t, "80 5\nab"), gz(t, "zz 1\na"), gz(t, "80 1\na90 1\nb85 1\nc"), gz(t, "80 -1\n"), gz(t, "80 3\n\x01ab"), gz(t, "80 6\n\x01256:a")} {
		if _, err := readSlugTable(broken); err == nil {
			t.Errorf("readSlugTable(%q) = nil", broken)
		}
	}
	if _, err := readSlugTable(gz(t, "80 3\na\x00b81 1\nc")); err == nil {
		t.Error("overlapping records taken")
	}
	if got, err := readSlugTable(gz(t, "80 3\na\x00b82 1\nc")); err != nil || len(got) != 2 {
		t.Errorf("adjacent records: %+v, %v", got, err)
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

// The bounds of the character classes and of the digits Python takes, as Home Assistant's
// image derives them.
func TestServiceOfNameAtTheBounds(t *testing.T) {
	for _, tc := range []struct {
		name, slug string
	}{
		{"a\u0080b", "ab"}, // the first code point of the table has no text
		{"&#x6a;&#x6A;&#x6f;&#x6F;", "jjoo"},
		{"x&zeta;y", "x_y"},
		{"x&Alpha;y", "x_y"},
		{"x&Zeta;y", "x_y"},
		{"&#" + strings.Repeat("0", 4297) + "106;", "j"}, // 4300 digits
		{"&#" + strings.Repeat("0", 4298) + "106;", strings.Repeat("0", 4298) + "106"},
	} {
		if got := serviceOfName(tc.name); got != "mobile_app_"+tc.slug {
			t.Errorf("serviceOfName(%.20q) = %.40q, want %.40q", tc.name, got, tc.slug)
		}
	}
	if got := alnum("a_z0-9"); got != "az09" {
		t.Errorf("alnum = %q", got)
	}
}

func FuzzServiceOfName(f *testing.F) {
	for _, s := range []string{"Pixel 9", "Markus’s iPhone", "张三", "&amp;", "a,5", "\xff", "e\u0301", "\u036d\u0365\u036b", "\u05b8\u200d\u05b4\u05b1", "9 &\u2028#65;", "&#38;#x41;", "1\u2019,0", "&#99999999;&#65;"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		service := serviceOfName(name)
		// Home Assistant's form: mobile_app, then letters, digits and single underscores,
		// never one at the end.
		if service != "mobile_app" && !serviceSlugPattern.MatchString(service) {
			t.Fatalf("serviceOfName(%q) = %q", name, service)
		}
		if len(name) > 2000 {
			return // the comparison takes quadratic time
		}
		if want := slowServiceOfName(name); service != want {
			t.Fatalf("serviceOfName(%q) = %q, step by step %q", name, service, want)
		}
	})
}

var (
	slowQuotes  = regexp.MustCompile(`'+`)
	slowNamed   = regexp.MustCompile(`&([0-9A-Za-z]+);`)
	slowDecimal = regexp.MustCompile(`&#([0-9]+);`)
	slowHex     = regexp.MustCompile(`&#x([0-9a-fA-F]+);`)
	slowOther   = regexp.MustCompile(`[^-a-z0-9]+`)
	slowDashes  = regexp.MustCompile(`-{2,}`)
)

// slowServiceOfName follows python-slugify line by line, with its expressions and with
// NFKD's own sorting (marks moved one by one), over the same tables: serviceOfName must
// give the same for every name.
func slowServiceOfName(name string) string {
	var parts []slugMark
	for _, r := range slowQuotes.ReplaceAllString("mobile_app_"+name, "-") {
		switch t := transliterate(r); {
		case r < 0x80:
			parts = append(parts, slugMark{text: string(r)})
		case t == slugPart:
			parts = append(parts, slugMark{class: 300}) // a mark without a text: in no one's way
		case strings.HasPrefix(t, slugPart):
			p, _ := partsOf(t)
			parts = append(parts, p...)
		default:
			parts = append(parts, slugMark{text: t})
		}
	}
	for i := range parts {
		for j := i; j > 0 && parts[j].class != 0 && parts[j-1].class > parts[j].class; j-- {
			parts[j-1], parts[j] = parts[j], parts[j-1]
		}
	}
	text := ""
	for _, p := range parts {
		text += p.text
	}
	text = slowNamed.ReplaceAllStringFunc(text, func(m string) string {
		if cp, ok := slugFolds().entities[m[1:len(m)-1]]; ok {
			return string(cp)
		}
		return m
	})
	for _, pass := range []struct {
		re   *regexp.Regexp
		skip int
		base int
	}{{slowDecimal, 2, 10}, {slowHex, 3, 16}} {
		failed := false
		out := pass.re.ReplaceAllStringFunc(text, func(m string) string {
			digits := m[pass.skip : len(m)-1]
			n, ok := new(big.Int).SetString(digits, pass.base)
			if !ok || pass.base == 10 && len(digits) > 4300 || n.Cmp(big.NewInt(0x10FFFF)) > 0 {
				failed = true
				return m
			}
			return string(rune(n.Int64()))
		})
		if !failed {
			text = out
		}
	}
	folded := ""
	for _, r := range text {
		switch t := slugFolds().texts[r]; {
		case r < 0x80:
			folded += strings.ToLower(string(r))
		case t != "":
			folded += t
		default:
			folded += "\u00b7"
		}
	}
	folded = slowQuotes.ReplaceAllString(folded, "")
	out := []rune{}
	for i, r := range []rune(folded) {
		rs := []rune(folded)
		if r == ',' && i > 0 && i+1 < len(rs) && isDecimal(rs[i-1]) && isDecimal(rs[i+1]) {
			continue
		}
		out = append(out, r)
	}
	slug := slowDashes.ReplaceAllString(slowOther.ReplaceAllString(string(out), "-"), "-")
	return strings.ReplaceAll(strings.Trim(slug, "-"), "-", "_")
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
	if f, err := readSlugFold(gz(t, "E last 10FFFF\nF 80 a\nF 10FFFF b\n")); err != nil || f.entities["last"] != 0x10FFFF || len(f.texts) != 2 {
		t.Errorf("readSlugFold of the outermost code points = %+v, %v", f, err)
	}
}
