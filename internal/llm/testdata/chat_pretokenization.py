"""Generate the chat pre-tokenization reference corpus for internal/llm.

Reference: tiktoken 0.14.0 encode_ordinary (cl100k_base and o200k_base).
Requires Python 3.12+ and tiktoken==0.14.0. The first run downloads the two
rank files; set TIKTOKEN_CACHE_DIR to reuse an existing cache.

Usage:
    python3 internal/llm/testdata/chat_pretokenization.py > internal/llm/testdata/chat_pretokenization.json
"""

from __future__ import annotations

import json
import random
import sys

import tiktoken
from tiktoken_ext import openai_public

REFERENCE = "tiktoken 0.14.0 encode_ordinary"
SEED = 460
RANDOM_CASE_COUNT = 500
MAX_RANDOM_RUNES = 48
MAX_RANDOM_BYTES = 256
ENCODINGS = ("cl100k_base", "o200k_base")

# All 25 Unicode White_Space code points.
WHITE_SPACE_CODEPOINTS = (
    0x0009,
    0x000A,
    0x000B,
    0x000C,
    0x000D,
    0x0020,
    0x0085,
    0x00A0,
    0x1680,
    0x2000,
    0x2001,
    0x2002,
    0x2003,
    0x2004,
    0x2005,
    0x2006,
    0x2007,
    0x2008,
    0x2009,
    0x200A,
    0x2028,
    0x2029,
    0x202F,
    0x205F,
    0x3000,
)

# Alphabet covering every pattern class for deterministic random cases.
RANDOM_ALPHABET = (
    "a",
    "b",
    "e",
    "I",
    "A",
    "B",
    "s",
    "S",
    "d",
    "m",
    "t",
    "l",
    "L",
    "v",
    "r",
    "\u017f",  # long s
    "\u00c0",  # Lu
    "\u00e9",  # Ll
    "\u01c5",  # Lt
    "\u1fbc",  # Lt
    "\u02b0",  # Lm
    "\u05d0",  # Lo
    "\u4e2d",  # Lo
    "\u0301",  # Mn
    "\u0903",  # Mc
    "\u20dd",  # Me
    "0",
    "1",
    "9",
    "\u0660",  # Nd non-ASCII
    "\u0966",  # Nd non-ASCII
    "\u2160",  # Nl
    "\u00bd",  # No
    "\u00b2",  # No
    " ",
    "\t",
    "\n",
    "\r",
    "\x0b",
    "\x0c",
    "\u0085",
    "\u00a0",
    "\u2028",
    "\u2029",
    "\u3000",
    "'",
    "\u2019",
    "!",
    "?",
    "/",
    ".",
    ",",
    '"',
    "(",
    ")",
    "\u0295",  # U+0295 (Ll in Unicode 16, Lo in Unicode 17)
    "\u088f",  # Unicode 17-only Lo
    "\U00016ff4",  # Unicode 17-only Nl
    "\u1c89",  # Cyrillic Lu
    "\u1c8a",  # Cyrillic Ll
    "\u0378",  # unassigned Cn
    "\u1e9e",  # sharp S
    "\u00df",  # sharp s
    "\u0130",  # dotted I
    "\u0131",  # dotless i
    "\U0001f680",  # emoji
    "\u200d",  # ZWJ
    "\ufe0f",  # variation selector
    "\U000e0001",  # tag character
    "\ufffd",  # replacement character
)


def decode_go_utf8(raw: bytes) -> str:
    """Decode raw bytes using Go's string([]rune(raw)) replacement semantics.

    At each offset, decode one strict UTF-8 code point (rejecting overlongs,
    surrogates, and out-of-range code points); otherwise emit U+FFFD and
    advance by one byte.
    """
    out: list[str] = []
    i = 0
    n = len(raw)
    while i < n:
        b0 = raw[i]
        if b0 < 0x80:
            width = 1
        elif 0xC2 <= b0 <= 0xDF:
            width = 2
        elif 0xE0 <= b0 <= 0xEF:
            width = 3
        elif 0xF0 <= b0 <= 0xF4:
            width = 4
        else:
            width = 0

        if width > 0 and i + width <= n:
            try:
                ch = raw[i : i + width].decode("utf-8", errors="strict")
            except UnicodeDecodeError:
                out.append("\ufffd")
                i += 1
            else:
                assert len(ch) == 1
                out.append(ch)
                i += width
        else:
            out.append("\ufffd")
            i += 1
    return "".join(out)


def split_pieces(pat_str: str, text: str) -> list[bytes]:
    """Extract exact Rust regex split pieces for text using tiktoken."""
    if not text:
        return []
    subs: dict[bytes, int] = {}
    next_id = 0
    n = len(text)
    for start in range(n):
        for end in range(start + 1, n + 1):
            piece_bytes = text[start:end].encode("utf-8")
            if piece_bytes not in subs:
                subs[piece_bytes] = next_id
                next_id += 1
    splitter = tiktoken.Encoding(
        name="piece_extractor",
        pat_str=pat_str,
        mergeable_ranks=subs,
        special_tokens={},
    )
    token_ids = splitter.encode_ordinary(text)
    pieces = [splitter.decode_single_token_bytes(tok) for tok in token_ids]
    joined = b"".join(pieces)
    assert joined == text.encode("utf-8"), (
        f"split pieces did not reconstruct input: {joined!r} != {text.encode('utf-8')!r}"
    )
    return pieces


def record_encoding(
    enc: tiktoken.Encoding, pat_str: str, text: str
) -> dict[str, list[int]]:
    """Record split byte ends and per-piece BPE token counts for one encoding."""
    pieces = split_pieces(pat_str, text)
    ends: list[int] = []
    counts: list[int] = []
    concatenated: list[int] = []
    offset = 0
    for piece in pieces:
        assert len(piece) > 0, f"empty piece for {text!r}"
        offset += len(piece)
        ends.append(offset)
        piece_tokens = enc._encode_single_piece(piece)
        assert len(piece_tokens) > 0, f"empty token list for piece {piece!r}"
        counts.append(len(piece_tokens))
        concatenated.extend(piece_tokens)

    expected_tokens = enc.encode_ordinary(text)
    assert concatenated == expected_tokens, (
        f"per-piece tokens diverged from encode_ordinary for {text!r}"
    )
    assert sum(counts) == len(expected_tokens), (
        f"per-piece token sum diverged for {text!r}"
    )
    assert offset == len(text.encode("utf-8"))
    if text == "":
        assert ends == [] and counts == []
    return {"ends": ends, "tokens": counts}


def fixed_cases() -> list[tuple[str, str, str | None]]:
    """Return fixed (name, text, raw_hex_or_none) cases covering all classes."""
    cases: list[tuple[str, str, str | None]] = [
        # Empty
        ("empty", "", None),
        # Letters
        ("letters ascii lower", "hello", None),
        ("letters ascii upper", "HELLO", None),
        ("letters camel case", "HelloWorld", None),
        ("letters accented upper", "\u00c0\u00c9", None),
        ("letters accented mixed", "\u00c0\u00e9\u00d6\u00fc", None),
        ("letters acronym camel", "HTMLParser", None),
        ("letters titlecase Dz", "\u01c5", None),
        ("letters titlecase Greek", "\u1fbc", None),
        ("letters titlecase with lower", "\u01c5a", None),
        ("letters titlecase between cased", "A\u01c5b", None),
        ("letters modifier Lm", "\u02b0", None),
        ("letters modifier inside word", "a\u02b0b", None),
        ("letters modifier after upper", "A\u02b0B", None),
        ("letters Lo Hebrew", "\u05d0", None),
        ("letters Lo CJK", "\u4e2d\u6587", None),
        ("letters Lo mixed with ASCII", "A\u05d0\u4e2db", None),
        ("letters after dot prefix", ".abc", None),
        ("letters after quote prefix", '"abc', None),
        ("letters after space prefix", " abc", None),
        ("letters after bang upper", "!Hello", None),
        ("letters after CR prefix", "\rabc", None),
        ("letters after LF prefix", "\nabc", None),
        ("letters after CRLF prefix", "\r\nabc", None),
        ("letters upper after CR prefix", "\rHello", None),
        ("letters upper after LF prefix", "\nHello", None),
        # Marks
        ("marks Mn decomposed e acute", "e\u0301", None),
        ("marks Mn between cased", "A\u0301b", None),
        ("marks Mn stacked", "e\u0301\u0302", None),
        ("marks Mc visarga", "\u0903", None),
        ("marks Mc after Devanagari", "\u0915\u0903", None),
        ("marks Mc between cased", "A\u0903b", None),
        ("marks Me enclosing circle", "\u20dd", None),
        ("marks Me after letter", "a\u20dd", None),
        ("marks Me between cased", "A\u20ddb", None),
        ("marks Mn no base", "\u0301", None),
        ("marks Mn after space", " \u0301", None),
        # Numbers
        ("numbers 1 digit", "1", None),
        ("numbers 2 digits", "12", None),
        ("numbers 3 digits", "123", None),
        ("numbers 4 digits", "1234", None),
        ("numbers 5 digits", "12345", None),
        ("numbers 6 digits", "123456", None),
        ("numbers 7 digits", "1234567", None),
        ("numbers Nd Arabic-Indic", "\u0660\u0661\u0662", None),
        ("numbers Nd Arabic-Indic 5", "\u0660\u0661\u0662\u0663\u0664", None),
        ("numbers Nd Devanagari", "\u0966", None),
        ("numbers Nl Roman", "\u2160", None),
        ("numbers Nl Roman 4", "\u2160\u2161\u2162\u2163", None),
        ("numbers No fraction", "\u00bd", None),
        ("numbers No superscript", "\u00b2", None),
        ("numbers No run 4", "\u00bd\u00b2\u00b3\u00b9", None),
        ("numbers after lower letter", "a1", None),
        ("numbers 4 digits after letters", "abc1234", None),
        ("numbers 6 digits after upper", "A123456", None),
        ("numbers between letters", "foo42bar", None),
    ]

    # Whitespace: every one of the 25 White_Space runes alone, before a letter,
    # at end, between punctuation, and as a pair between letters.
    for cp in WHITE_SPACE_CODEPOINTS:
        ch = chr(cp)
        tag = f"U+{cp:04X}"
        cases.append((f"ws {tag} alone", ch, None))
        cases.append((f"ws {tag} before letter", ch + "a", None))
        cases.append((f"ws {tag} at end", "a" + ch, None))
        cases.append((f"ws {tag} between punctuation", "!" + ch + "!", None))
        cases.append((f"ws {tag} pair between letters", "a" + ch + ch + "b", None))

    cases.extend(
        [
            # Line breaks
            ("line break CRLF", "\r\n", None),
            ("line break double CRLF", "\r\n\r\n", None),
            ("line break triple LF", "\n\n\n", None),
            ("line break spaces before LF", "   \n", None),
            ("line break spaces before LF text", "a   \nb", None),
            ("line break spaces then CRLF then text", "  \r\nhello", None),
            ("line break text spaces CRLF text", "a  \r\nb", None),
            # Trailing whitespace and interior multi-space
            ("trailing 1 space", "a ", None),
            ("trailing 2 spaces", "a  ", None),
            ("trailing 3 spaces", "a   ", None),
            ("trailing tab", "a\t", None),
            ("trailing two tabs", "a\t\t", None),
            ("trailing mixed space LF spaces", "a \n  ", None),
            ("trailing mixed spaces CRLF space tab", "a  \r\n \t", None),
            ("trailing mixed space LF CRLF spaces", " \n\r\n  ", None),
            ("interior double space before word", "hello  world", None),
            ("leading double space before word", "  hello", None),
            # Contractions after a letter
            ("contraction lower s", "I's", None),
            ("contraction upper S", "I'S", None),
            ("contraction long s", "I'\u017f", None),
            ("contraction long s before letter", "I'\u017fa", None),
            ("contraction lower d", "I'd", None),
            ("contraction upper D", "I'D", None),
            ("contraction lower m", "I'm", None),
            ("contraction lower t", "I't", None),
            ("contraction lower ll", "I'll", None),
            ("contraction upper LL", "I'LL", None),
            ("contraction mixed lL", "I'lL", None),
            ("contraction lower ve", "I've", None),
            ("contraction lower re", "I're", None),
        ]
    )

    # Every case-folded contraction alternative after a letter and before a letter.
    for form in (
        "s",
        "S",
        "\u017f",
        "d",
        "D",
        "m",
        "M",
        "t",
        "T",
        "ll",
        "lL",
        "Ll",
        "LL",
        "ve",
        "vE",
        "Ve",
        "VE",
        "re",
        "rE",
        "Re",
        "RE",
    ):
        cases.append((f"contraction form {form!a} after letter", "I'" + form, None))
        cases.append((f"contraction form {form!a} before letter", "I'" + form + "a", None))

    cases.extend(
        [
            # Contractions alone
            ("contraction alone s", "'s", None),
            ("contraction alone S", "'S", None),
            ("contraction alone long s", "'\u017f", None),
            ("contraction alone d", "'d", None),
            ("contraction alone m", "'m", None),
            ("contraction alone t", "'t", None),
            ("contraction alone ll", "'ll", None),
            ("contraction alone LL", "'LL", None),
            ("contraction alone lL", "'lL", None),
            ("contraction alone ve", "'ve", None),
            ("contraction alone re", "'re", None),
            # Non-contractions
            ("non-contraction apostrophe x after letter", "I'x", None),
            ("non-contraction apostrophe x alone", "'x", None),
            ("non-contraction right single quote after letter", "I\u2019s", None),
            ("non-contraction right single quote alone", "\u2019s", None),
            # Punctuation
            ("punctuation space bang question", " ?!", None),
            ("punctuation question bang run", "?!?", None),
            ("punctuation space bang question dots", " !?...", None),
            ("punctuation then slash in word", "a!/b", None),
            ("punctuation parens comma slash", "),/", None),
            ("punctuation space bang triple slash", " !///", None),
            ("punctuation then CRLF", "!?\r\n", None),
            ("punctuation space then CRLF LF", " !?\r\n\n", None),
            ("punctuation slash CRLF text", "a!/\r\nb", None),
            # Unicode versions
            ("unicode U+0295 between cased", "A\u0295b", None),
            ("unicode U+0295 between upper and upper", "A\u0295B", None),
            ("unicode U+0295 between upper and camel", "A\u0295Ba", None),
            ("unicode U+0295 before camel", "\u0295Ba", None),
            ("unicode U+0295 between lower and upper", "a\u0295B", None),
            ("unicode U+0295 alone", "\u0295", None),
            ("unicode 17 U+088F dot com", "\u088f.com", None),
            ("unicode 17 U+088F between letters", "a\u088fb", None),
            ("unicode 17 U+088F between digits", "1\u088f2", None),
            ("unicode 17 U+16FF4 between letters", "a\U00016ff4b", None),
            ("unicode 17 U+16FF4 between digits", "1\U00016ff42", None),
            ("unicode U+1C89 between letters", "A\u1c89b", None),
            ("unicode U+1C8A between letters", "A\u1c8ab", None),
            ("unicode U+1C89 between digits", "1\u1c892", None),
            ("unicode unassigned U+0378 alone", "\u0378", None),
            ("unicode unassigned U+0378 between letters", "a\u0378b", None),
            ("unicode unassigned U+0378 after space", " \u0378", None),
            # Other
            ("other emoji rocket", "\U0001f680", None),
            ("other emoji in sentence", "Hello \U0001f680 world", None),
            (
                "other ZWJ family",
                "\U0001f468\u200d\U0001f469\u200d\U0001f467\u200d\U0001f466",
                None,
            ),
            ("other ZWJ between letters", "a\U0001f468\u200d\U0001f4bbb", None),
            ("other variation selector heart", "\u2764\ufe0f", None),
            ("other variation selector keycap", "1\ufe0f\u20e3", None),
            ("other tag character U+E0001", "\U000e0001", None),
            ("other tag character between letters", "a\U000e0001b", None),
            ("other endoftext ordinary", "<|endoftext|>", None),
            ("other endoftext surrounded", "before<|endoftext|>after", None),
            ("other sharp s and dotted I", "\u1e9e\u00df\u0130\u0131", None),
            ("other sharp S between letters", "A\u1e9eb", None),
            ("other sharp s between letters", "A\u00dfb", None),
            ("other dotted I between letters", "A\u0130b", None),
            ("other dotless i between letters", "A\u0131b", None),
        ]
    )

    # Invalid UTF-8 cases recorded with raw_hex and Go-replaced text.
    raw_hex_cases = (
        ("invalid utf-8 lone ff", "ff"),
        ("invalid utf-8 truncated e282", "e282"),
        ("invalid utf-8 overlong c0af", "c0af"),
        ("invalid utf-8 surrogate eda080", "eda080"),
        ("invalid utf-8 between letters", "61ff62"),
        ("invalid utf-8 mixed ff a e282", "ff61e282"),
        ("invalid utf-8 truncated 4-byte", "f09f92"),
        ("invalid utf-8 above max rune", "f4908080"),
    )
    for name, raw_hex in raw_hex_cases:
        raw = bytes.fromhex(raw_hex)
        cases.append((name, decode_go_utf8(raw), raw_hex))

    return cases


def random_cases() -> list[tuple[str, str, str | None]]:
    """Return deterministic random cases seeded with SEED."""
    rng = random.Random(SEED)
    cases: list[tuple[str, str, str | None]] = []
    for idx in range(RANDOM_CASE_COUNT):
        length = rng.randint(1, MAX_RANDOM_RUNES)
        chars = [rng.choice(RANDOM_ALPHABET) for _ in range(length)]
        text = "".join(chars)
        while len(text.encode("utf-8")) > MAX_RANDOM_BYTES:
            chars.pop()
            text = "".join(chars)
        assert len(text) > 0
        cases.append((f"random {idx:03d}", text, None))
    return cases


def main() -> None:
    assert tiktoken.__version__ == "0.14.0", (
        f"expected tiktoken 0.14.0, got {tiktoken.__version__}"
    )

    encoders = {name: tiktoken.get_encoding(name) for name in ENCODINGS}
    patterns = {name: getattr(openai_public, name)()["pat_str"] for name in ENCODINGS}

    all_inputs = fixed_cases() + random_cases()
    seen_names: set[str] = set()
    records: list[dict[str, object]] = []
    for name, text, raw_hex in all_inputs:
        assert name not in seen_names, f"duplicate case name: {name}"
        seen_names.add(name)
        entry: dict[str, object] = {"name": name}
        if raw_hex is not None:
            entry["raw_hex"] = raw_hex
        entry["text"] = text
        for enc_name in ENCODINGS:
            entry[enc_name] = record_encoding(
                encoders[enc_name], patterns[enc_name], text
            )
        records.append(entry)

    out = sys.stdout
    out.write("{\n")
    out.write(f'  "reference": {json.dumps(REFERENCE, ensure_ascii=True)},\n')
    out.write(f'  "seed": {SEED},\n')
    out.write('  "cases": [\n')
    for i, entry in enumerate(records):
        suffix = "," if i + 1 < len(records) else ""
        line = json.dumps(entry, ensure_ascii=True, separators=(",", ":"))
        out.write(f"    {line}{suffix}\n")
    out.write("  ]\n")
    out.write("}\n")


if __name__ == "__main__":
    main()
