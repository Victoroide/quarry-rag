package textutil

import (
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"golang.org/x/text/unicode/norm"
)

func TestWords(t *testing.T) {
	tests := []struct {
		name, text string
		want       []string
		unspaced   bool
	}{
		{name: "nothing", text: ""},
		{name: "no word", text: " .,-_'\n\t| --- |"},
		{name: "lower case and order", text: "The valve, THE Valve", want: []string{"the", "valve", "the", "valve"}},
		{name: "a code falls into its parts", text: "KX-200/b_7", want: []string{"kx", "200", "b", "7"}},
		{name: "an apostrophe separates", text: "don't l’eau", want: []string{"don", "t", "l", "eau"}},
		{name: "numbers", text: "1,234.5 and 3.14, 2.", want: []string{"1,234.5", "and", "3.14", "2"}},
		{name: "a dot needs a digit on both sides", text: "v1.x .5 5. a.1 1..2", want: []string{"v1", "x", "5", "5", "a", "1", "1", "2"}},
		{name: "a version", text: "v1.27.5", want: []string{"v1.27.5"}},
		{name: "digits of another script", text: "١٢٫٥ ٣.٤", want: []string{"١٢", "٥", "٣.٤"}},
		{name: "accents stay", text: "Año ANO Übergröße", want: []string{"año", "ano", "übergröße"}},
		{name: "composed and decomposed", text: "cafe\u0301 café", want: []string{"café", "café"}},
		{name: "a letter that composes only in lower case", text: "T\u0308 \u1E97", want: []string{"\u1E97", "\u1E97"}},
		{name: "superscripts and fractions", text: "m² ½", want: []string{"m²", "½"}},
		{name: "marks without a letter", text: "हिन्दी", want: []string{"हिन्दी"}},
		{name: "Korean has spaces", text: "비밀번호를 재설정하는 방법", want: []string{"비밀번호를", "재설정하는", "방법"}},
		{name: "Chinese", text: "如何重置我的密码？错误代码 E1234", want: []string{"e1234"}, unspaced: true},
		{name: "Japanese", text: "APIキーを再発行する方法は？ データベースKX200の", want: []string{"api", "kx200"}, unspaced: true},
		{name: "half-width kana", text: "ﾃﾞｰﾀ v2", want: []string{"v2"}, unspaced: true},
		{name: "Thai", text: "รีเซ็ตรหัสผ่าน PIN ๑๒.๓", want: []string{"pin"}, unspaced: true},
		{name: "a dot before a Thai digit", text: "1.๒", want: []string{"1"}, unspaced: true},
		{name: "a dot or comma after a Thai digit", text: "๑.5 ๑,234", want: []string{"5", "234"}, unspaced: true},
		{name: "a mark without a letter", text: "\u2764\ufe0f valve\ufe0f \u0301a", want: []string{"valve\ufe0f", "a"}},
		{name: "a sign that consists of a symbol and a mark", text: "p \u2adcq", want: []string{"p", "q"}},
		{name: "invalid bytes separate", text: "a\xffb", want: []string{"a", "b"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, unspaced := Words(test.text)
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.unspaced, unspaced)
		})
	}
}

func FuzzWords(f *testing.F) {
	for _, seed := range []string{"The valve KX-200 costs 1,234.5", "T\u0308 año İI ΑΣ", "如何 E1234 ﾃﾞｰﾀ", "1.2,3..4 ٣.٤ ๑.5", "\u2764\ufe0f \u0301a", "a\xff\u0301b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		words, _ := Words(text)
		for _, word := range words {
			if word == "" || !norm.NFC.IsNormalString(word) {
				t.Fatalf("word %q of %q", word, text)
			}
			for i, r := range word {
				if isWithoutSpaces(r) || !unicode.In(r, unicode.L, unicode.M, unicode.N) && (i == 0 || r != '.' && r != ',') {
					t.Fatalf("word %q of %q holds %q", word, text, r)
				}
			}
		}
		again, unspaced := Words(strings.Join(words, " "))
		if unspaced || !assert.ObjectsAreEqual(words, again) {
			t.Fatalf("the words %q of %q split into %q", words, text, again)
		}
	})
}
