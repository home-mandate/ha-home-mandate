# SPDX-License-Identifier: AGPL-3.0-or-later
"""Generates internal/hass/slugtable.gz from the Home Assistant image the E2E tests pin.

Home Assistant names the notify service of a Companion App device
slugify("mobile_app_" + name) (homeassistant.util.slugify, python-slugify with
text-unidecode). The Go side (internal/hass/slug.go) repeats that with this table: for
every code point of the Basic Multilingual Plane from U+0080, and for every code point
beyond it that NFKD changes or that is a combining mark, the text python-slugify makes of
it after NFKD and the transliteration, i.e.
text_unidecode.unidecode(unicodedata.normalize("NFKD", c)).

NFKD sorts the combining marks of a run (of one code point or of several) by their
combining class. A mark with a text of its own therefore moves its text: a code point
whose decomposition has one is written as its parts, each with its combining class, and
so is one that is marks only (it does not end a run). Every other code point has a part of
class 0, which ends the run.

The texts are text-unidecode's (Artistic License or GPLv2+, derived from Sean M. Burke's
Text::Unidecode), used under the GPL-2.0-or-later option (internal/hass/NOTICE.text-unidecode).

The table is gzip of records "<first code point, hex> <length of texts, bytes>\n" each
followed by the texts of its code points, separated by \x00. A text in parts is
"\x01<class>:<text>" for each part, a lone "\x01" for marks without any text.

Run it inside the pinned image (e2e/env_test.go haImage), isolated, e.g.

    podman run --rm -v "$PWD/tools/hassslug:/gen:ro" --entrypoint python3 \
        docker.io/homeassistant/home-assistant:2026.9.4 -I /gen/generate.py \
        > internal/hass/slugtable.gz

With the argument "fold" it writes internal/hass/slugfold.gz instead: what python-slugify
does after it decoded HTML entities. That is gzip of lines "E <name> <code point, hex>"
for every entity name it decodes (html.entities.name2codepoint, HTML 4) and lines
"F <code point, hex> <text>" for every code point from U+0080 whose text after NFKD and
lower() is not a single separator: its letters and digits, commas and apostrophes, and
"-" for anything else.

With the argument "corpus" it writes internal/hass/testdata/slugify_corpus.json instead:
names drawn at random (a fixed seed) from many scripts and the characters slugify treats
on its own, each with the service Home Assistant derives. "sample <count> <seed>" writes
as many names of the second half's kind, for a check beyond the corpus.
"""

import gzip
import json
import random
import sys
import unicodedata

import text_unidecode

PARTS = "\x01"


def translit(c):
    """The text of c, in parts where Go has to sort them."""
    parts = [(unicodedata.combining(d), text_unidecode.unidecode(d)) for d in unicodedata.normalize("NFKD", c)]
    text = "".join(t for _, t in parts)
    if any(ord(ch) > 0x7E or ord(ch) < 0x20 and ch != "\n" for ch in text):
        sys.exit("U+%04X has a text the table cannot hold" % ord(c))
    if any(k and t for k, t in parts):
        return "".join("%s%d:%s" % (PARTS, k, t) for k, t in parts if t or not k)
    if all(k for k, _ in parts):
        return PARTS
    return text


def main():
    if len(text_unidecode._replaces) > 0xFFFF:
        sys.exit("text_unidecode covers more than the BMP: the Go side drops the rest")
    for cp in range(0x80):
        if text_unidecode.unidecode(chr(cp)) != chr(cp):
            sys.exit("ASCII is not kept: U+%04X" % cp)
    ranges = [[0x80, 0xFFFF]]
    # Beyond the BMP text_unidecode drops a code point, so it has no text unless NFKD
    # turns it into one of the BMP: those are taken, in runs, and the combining marks.
    for cp in range(0x10000, 0x110000):
        if unicodedata.normalize("NFKD", chr(cp)) != chr(cp) or unicodedata.combining(chr(cp)):
            if ranges[-1][0] > 0xFFFF and cp - ranges[-1][1] <= 64:
                ranges[-1][1] = cp
            else:
                ranges.append([cp, cp])
    out = bytearray()
    for lo, hi in ranges:
        data = "\x00".join(translit(chr(cp)) for cp in range(lo, hi + 1)).encode("ascii")
        out += b"%X %d\n" % (lo, len(data)) + data
    sys.stdout.buffer.write(gzip.compress(bytes(out), compresslevel=9, mtime=0))


def fold_text(cp):
    """The text of code point cp, decoded from an entity, after NFKD and lower()."""
    try:
        text = unicodedata.normalize("NFKD", chr(cp)).lower()
    except ValueError:
        text = chr(cp).lower()
    out = ""
    for ch in text:
        keep = ch.isascii() and (ch.isalnum() or ch in ",'")
        piece = ch if keep else "-"
        if not (piece == "-" and out.endswith("-")):
            out += piece
    return out


def fold():
    from html.entities import name2codepoint

    lines = []
    for name, cp in sorted(name2codepoint.items()):
        if not name.isalnum():
            sys.exit("entity name %r is not alphanumeric" % name)
        lines.append("E %s %X" % (name, cp))
    for cp in range(0x80, 0x110000):
        text = fold_text(cp)
        if text != "-":
            lines.append("F %X %s" % (cp, text))
    data = ("\n".join(lines) + "\n").encode("ascii")
    sys.stdout.buffer.write(gzip.compress(data, compresslevel=9, mtime=0))


def corpus():
    from homeassistant.util import slugify

    rng = random.Random(297)
    pools = [
        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
        " -_'.,;&#()!?/:+",
        "äöüÄÖÜßéèêëàáâãåæçñøœłđþıİĳſẞǅǄ\u2019\u2018\u201c\u201d\u2013\u2014\u00a0\u202f",
        "\u0300\u0301\u0302\u0308\u0327\u0345\u20dd\ufe0f\u200d",
        "\U0001f4f1\U0001f600\u2764\u2b50\u2600\U0001f1e9\U0001f1ea\U0001d401\U0001d7d8\u2167\u00bd\u00b2\u2122\u2103\u212a\uff26\ufb01",
        "\u5f20\u4e09\u674e\u0627\u0644\u05d0\u0e01\uac00\ud55c\u3042\u30a2\u0915\ufdfa\ufffd\ue000\u0f00",
    ]
    names = ["amp", "eacute", "#65", "#x41", "lt", "apos", "nbsp", "amp;#65", "#38;#x41", "#x26;amp", "#304",
             "Eacute", "#39", "#44", "notin", "#99999999", "#xFF21", "Sigma", "sup2", "#xD800", "#0"]
    # Quotes and commas between digits: python-slugify removes the quotes first.
    pieces = ["1\u2019,0", "2,\u20183", "\u2019,", ",\u2019", "4\u2019\u2019,5", "6\u2018,\u20197", "8'9", "1,'2"]
    out = []
    for _ in range(1500):
        text = ""
        for _ in range(rng.randint(1, 14)):
            r = rng.random()
            if r < 0.04:
                text += "&" + rng.choice(names) + ";"
            elif r < 0.08:
                text += rng.choice(pieces)
            else:
                text += rng.choice(rng.choices(pools, weights=[6, 3, 4, 1, 2, 2])[0])
        out.append([text, slugify("mobile_app_" + text)])
    out += sample(1500, 2970)
    write(out)


def sample(count, seed):
    """Names of the kinds whose parts move or stand for characters of their own: marks with
    a text, among other marks, characters that end their run and characters that do not;
    ampersands, digits and semicolons next to them; line separators and U+FFFD."""
    from homeassistant.util import slugify

    rng = random.Random(seed)
    marks, silent, composed = [], [], []
    for cp in range(0x80, 0x110000):
        if 0xD800 <= cp <= 0xDFFF:
            continue
        parts = [(unicodedata.combining(d), text_unidecode.unidecode(d)) for d in unicodedata.normalize("NFKD", chr(cp))]
        if all(k and not t for k, t in parts):
            silent.append(chr(cp))
        elif any(k and t for k, t in parts):
            (marks if all(k for k, _ in parts) else composed).append(chr(cp))
    latin = [chr(cp) for cp in range(0x363, 0x370)]
    hebrew = [chr(cp) for cp in range(0x5B0, 0x5BD)]
    pools = [marks, latin, hebrew, silent, composed, ["\u2028", "\u2029", "\u202f", "\ufffd", "\u034f", "\u200d", "\U0001f4f1"],
             list("aeimt019"), ["&", "&", ";", "#", "#x", "&#", "&#x", ",", "'", " ", "\u2019"],
             ["&amp;", "&#65;", "&#x41;", "&#38;", "&#867;", "&eacute;", "&#1425;", "&#99999999;"], ["\u00e9", "\uac01", "\ufdfa", "\u5f20"]]
    out = []
    for _ in range(count):
        weights = rng.choice([[4, 4, 4, 3, 2, 2, 3, 1, 0, 1], [1, 1, 1, 1, 1, 3, 4, 6, 3, 1], [1, 0, 0, 0, 0, 0, 1, 0, 0, 0]])
        text = "".join(rng.choice(rng.choices(pools, weights=weights)[0]) for _ in range(rng.randint(1, 16)))
        out.append([text, slugify("mobile_app_" + text)])
    return out


def write(pairs):
    sys.stdout.write("[\n" + ",\n".join(json.dumps(pair, ensure_ascii=True) for pair in pairs) + "\n]\n")


if sys.argv[1:] == ["corpus"]:
    corpus()
elif sys.argv[1:2] == ["sample"]:
    write(sample(int(sys.argv[2]), int(sys.argv[3])))
elif sys.argv[1:] == ["fold"]:
    fold()
else:
    main()
