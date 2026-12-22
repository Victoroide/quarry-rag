package extractor

import "testing"

func TestDOCXPhoneticGuidesAreLeftOut(t *testing.T) {
	r, p := docxScriptText, docxScriptParagraph
	guide := func(reading, word string) string {
		return `<w:r><w:ruby><w:rubyPr><w:rubyAlign w:val="distributeSpace"/><w:lid w:val="ja-JP"/></w:rubyPr>` +
			`<w:rt>` + r(reading) + `</w:rt><w:rubyBase>` + r(word) + `</w:rubyBase></w:ruby></w:r>`
	}
	checkDOCXScriptRows(t, []docxScriptRow{
		{"one guide", p(guide("とうきょう", "東京"), r("は日本の首都です。")), "東京は日本の首都です。"},
		{"two guides", p(guide("とうきょう", "東京"), r("は"), guide("にほん", "日本"), r("の首都です。")), "東京は日本の首都です。"},
		{"tracked deletion", p(`<w:del w:id="1" w:author="a">`+guide("きょうと", "京都")+`</w:del>`, guide("とうきょう", "東京"), r("です。")), "東京です。"},
		{"tracked insertion", p(`<w:ins w:id="1" w:author="a">`+guide("とうきょう", "東京")+`</w:ins>`, r("です。")), "東京です。"},
		{"number", p(r("第"), guide("に", "2"), r("回")), "第2回"},
	})
}
