package textutil

import (
	"strings"
	"testing"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/assert"
)

type sentencesCase struct {
	name string
	want []string
	join string // stands between the sentences
}

func testSentences(t *testing.T, cases []sentencesCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SplitSentences(strings.Join(tc.want, tc.join)))
		})
	}
}

func TestSplitSentencesHandlesFullWidthTerminators(t *testing.T) {
	testSentences(t, []sentencesCase{
		{"unspaced", []string{"一。", "二！", "三？", "五｡", "六"}, ""},
		{"punctuation runs", []string{"本当？！", "次。"}, " "},
		{"existing boundaries", []string{"First.", "Second!?", "Third…", "Last"}, " "},
		{"ascii without whitespace", []string{"first.second!third?last"}, ""},
		{"after folding", []string{"你好!", "今天去吗?", "本当?!", "カー!", "はい"}, ""},
		{"closing marks", []string{"「はい。」", "（三。）", "次。"}, ""},
		{"closing mark before a comma", []string{"「はい。」、と言った。", "次"}, ""},
		{"closing mark before a particle", []string{"この法律(附則を除く。)は、施行する。", "「はい。」と言った。", "次"}, ""},
		{"question in brackets or quotes", []string{"他（真的?）去了“好吗?”他问。", "是"}, ""},
		{"no question of a script without spaces", []string{"a?b 한국?어 中?x x?中 1?2"}, ""},
		{"semicolon goes on", []string{"一；二;三"}, ""},
	})
	assert.Equal(t, []string{"First.", "中文。", "Next!", "Done"}, SplitSentences("First. 中文。Next! Done"))
	assert.Nil(t, SplitSentences(""))
}

func TestSentencesEndAtTheMarksOfOtherScripts(t *testing.T) {
	testSentences(t, []sentencesCase{
		{"Hindi", []string{"यह पहला वाक्य है।", "यह दूसरा है ।", "क्या यह तीसरा है?", "नहीं॥", "अंत"}, " "},
		{"Bengali", []string{"এটি প্রথম বাক্য।", "এটি দ্বিতীয়।"}, " "},
		{"Arabic", []string{"هل تعمل اليوم؟", "نعم؟!", "حقا!؟", "نعم."}, " "},
		{"Urdu", []string{"یہ پہلا جملہ ہے۔", "یہ دوسرا جملہ ہے۔"}, " "},
		{"Armenian", []string{"Սա առաջինն է։", "Սա երկրորդն է։"}, " "},
		{"Amharic", []string{"ይህ የመጀመሪያው ነው።", "ይህ ሁለተኛው ነው፧", "ሦስተኛ።"}, " "},
		{"Burmese", []string{"ပထမ ဝါကျ ဖြစ်သည်။", "ဒုတိယ ဝါကျ ဖြစ်သည်။"}, " "},
		{"Khmer", []string{"នេះជាប្រយោគទីមួយ។", "នេះជាប្រយោគទីពីរ។"}, " "},
		{"Mongolian", []string{"ᠨᠢᠭᠡ᠃", "ᠬᠣᠶᠠᠷ᠃"}, " "},
		{"Javanese", []string{"ꦲꦤ꧉", "ꦕꦫꦏ꧉"}, " "},
		{"without a space", []string{"यह है।", "वह है॥", "এটি।", "ဖြစ်သည်။", "ነው።", "ሁለት፧", "ሦስት፨", "አራት"}, ""},
		{"before a number", []string{"यह पहला है।", "2020 में"}, ""},
	})
}

// TestMarksThatEndNoSentence covers the places where a mark of the scripts above belongs to a number, an
// abbreviation, a quotation or a list, or does the work of a comma.
func TestMarksThatEndNoSentence(t *testing.T) {
	testSentences(t, []sentencesCase{
		{"numbers of a list", []string{"১। প্রথম কথা।", "২। দ্বিতীয় কথা।", "۳۔ تیسری بات۔"}, " "},
		{"letters of a list", []string{"ក។ ចំណុចទីមួយ។", "ខ។ ចំណុចទីពីរ។"}, " "},
		{"number of a verse", []string{"धर्मक्षेत्रे कुरुक्षेत्रे ॥ १ ॥", "दृष्ट्वा तु ॥१॥", "आचार्यम् ।। 1.2 ।।", "अत्र।"}, " "},
		{"number of a verse without a closing mark", []string{"ପରମ କାରଣ ॥୧", "ନୀଳ କଳେବର ॥ ୨", "ଦ୍ୱାରକା ନଗରେ ॥୩-୪", "ଶେଷ"}, " "},
		{"number of a verse between single dandas", []string{"ਜਤਨ ਬਤਾਈਐ ।੧।", "ਮਤਿ ਮਿਲੈ।੨।", "ਅੰਤ"}, " "},
		{"list behind a verse", []string{"यह है॥", "२.", "दूसरा है॥", "३। तीसरा"}, " "},
		{"section number", []string{"অধ্যায় ১।২ দেখুন।", "শেষ"}, " "},
		{"decimal and time", []string{"قیمت ۳۔۵ روپے ہے۔", "Ժամը 12։30 է։", "x"}, " "},
		{"joined initials", []string{"وہ پی۔ایچ۔ڈی ہیں۔", "ختم"}, " "},
		{"spaced initials", []string{"انہوں نے پی۔ ایچ۔ ڈی۔ مکمل کی۔", "ختم"}, " "},
		{"et cetera in Khmer", []string{"ផ្លែឈើ។ល។", "ហើយ។"}, " "},
		{"closing quotation mark", []string{`"यह ठीक है।" उसने कहा।`, "«هل تعمل؟» سأل."}, " "},
		{"closing bracket", []string{"यह (सच है।) ठीक है।", "वह (क्यों॥), नहीं।"}, " "},
		{"question without a space", []string{"نعم؟لا۔نعم"}, ""},
		{"little section", []string{"တစ်၊ နှစ်၊ သုံး ဖြစ်သည်။", "လေး"}, " "},
		{"commas of Balinese and Javanese", []string{"ᬓ᭞ ᬔ᭟", "ꦲ꧈ ꦤ꧉", "x"}, " "},
		{"leader dots", []string{"Contents ․․․ 7"}, ""},
	})
}

// TestEveryMarkOfUnicodeIsDecided fails when a new Unicode version adds a mark, so that somebody decides about it.
func TestEveryMarkOfUnicodeIsDecided(t *testing.T) {
	ends, others := 0, ""
	for r := range unicode.MaxRune {
		if !unicode.Is(unicode.Sentence_Terminal, r) {
			continue
		}
		if len(SplitSentences("कख"+string(r)+" ग")) == 2 {
			ends++
		} else {
			others += string(r)
		}
	}
	assert.Equal(t, "၊᭎᭞․꧈", others)
	assert.Equal(t, 165, ends)
}

func TestTextWithoutOtherMarksSplitsAsBefore(t *testing.T) {
	for text, want := range map[string][]string{
		"Dr. Smith paid 3.5 euros. \"Fine.\" he said... Then?! Yes": {"Dr.", "Smith paid 3.5 euros.", "\"Fine.\" he said...", "Then?!", "Yes"},
		" no mark ":     {" no mark "},
		"One.  Two. ":   {"One.", "Two."},
		". x":           {".", "x"},
		"第一。 第二":        {"第一。", "第二"},
		"ภาษาไทย ไม่มี": {"ภาษาไทย ไม่มี"},
	} {
		assert.Equal(t, want, SplitSentences(text), text)
	}
}

// Marks that end no sentence must not make a later step read the text before them again.
func TestSentencesTakeLinearTime(t *testing.T) {
	const size = 30_000
	for _, unit := range []string{"।", "१। ", "॥ 1", "॥ 1 ", "॥1.", "।1", "。)は", "पी۔ ", "a۔b", "۔ ا", "。」", "。)", "。!)", "!中", "word. ", "क ", "؟)", ". ।"} {
		texts := map[int]string{}
		for _, n := range []int{size, 4 * size, 16 * size} {
			texts[n] = strings.Repeat(unit, n/len(unit)) + "、"
		}
		linear, short, long := testutil.GrowsLinearlyInCPUTime(size, func(n int) { SplitSentences(texts[n]) })
		assert.True(t, linear, "%q: %v, and %v for four times the text", unit, short, long)
	}
}

func FuzzSplitSentencesKeepsTheText(f *testing.F) {
	for _, text := range []string{"यह है। ॥ १ ॥ अंत", "پی۔ ایچ۔ ڈی۔", "「はい。」、と", "你好!好?", "a. b… c!؟ d", "\xff। x", "。\u2001\xe2"} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		sentences := SplitSentences(text)
		if len(sentences) == 1 && sentences[0] == text {
			return
		}
		rest := strings.TrimSpace(text)
		for _, sentence := range sentences {
			after, found := strings.CutPrefix(rest, sentence)
			if !found || sentence == "" {
				t.Fatalf("%q: sentence %q is not at the start of %q", text, sentence, rest)
			}
			rest = strings.TrimSpace(after)
		}
		if rest != "" {
			t.Fatalf("%q: lost %q", text, rest)
		}
	})
}

func TestIsSentenceTerminalLeavesCommaMarks(t *testing.T) {
	for _, r := range "၊᭎᭞꧈․" {
		assert.False(t, IsSentenceTerminal(r), "%U", r)
	}
	for _, r := range ".!?။።。！？" {
		assert.True(t, IsSentenceTerminal(r), "%U", r)
	}
	assert.False(t, IsSentenceTerminal(','))
}
