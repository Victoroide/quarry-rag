package pipeline

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"
)

// densePairContext wraps both sides of a pair in the same substantial lead and
// tail so that the pair stays above the overlap threshold, as it does in the
// selector. The tail keeps full anchor windows after the compared span, and
// extra is text only the longer excerpt has.
type densePairContext struct{ lead, tail, extra string }

var (
	koreanPair = densePairContext{
		lead:  "위원회는 등록된 직원의 원격 근무 요청을 검토합니다. ",
		tail:  " 다음 회의 일정은 별도로 공유됩니다.",
		extra: " 추가 안내는 게시판에 있습니다.",
	}
	japanesePair = densePairContext{
		lead:  "総務部は申請書と機器管理同意書を毎週確認します。",
		tail:  "次回の会議日程は別途共有します。",
		extra: "追加の案内は掲示板にあります。",
	}
)

func (c densePairContext) text(body string) string {
	return sanitizeExcerpt(c.lead + body + c.tail)
}

// directions reports the four directional checks of a pair: both full
// comparisons, then each side as the cut candidate against the other side
// continued by extra text.
func (c densePairContext) directions(a, b string) (full, fullReversed, cutA, cutB bool) {
	ta, tb := c.text(a), c.text(b)
	return meaningBearingDifference(ta, tb, false),
		meaningBearingDifference(tb, ta, false),
		meaningBearingDifference(ta, tb+c.extra, true),
		meaningBearingDifference(tb, ta+c.extra, true)
}

// assertEquivalent requires every direction to keep the overlap penalty.
func (c densePairContext) assertEquivalent(t *testing.T, a, b string) {
	t.Helper()
	full, fullReversed, cutA, cutB := c.directions(a, b)
	assert.False(t, full, "full")
	assert.False(t, fullReversed, "full reversed")
	assert.False(t, cutA, "cut first")
	assert.False(t, cutB, "cut second")
}

// assertNegation requires full comparisons to differ both ways. A cut negated
// candidate differs; a cut affirmative cannot show that a negator was removed.
func (c densePairContext) assertNegation(t *testing.T, negated, plain string) {
	t.Helper()
	full, fullReversed, cutNegated, cutPlain := c.directions(negated, plain)
	assert.True(t, full, "full")
	assert.True(t, fullReversed, "full reversed")
	assert.True(t, cutNegated, "cut negated")
	assert.False(t, cutPlain, "cut affirmative")
}

func TestKoreanPredicateNegation(t *testing.T) {
	c := koreanPair

	t.Run("lexical forms keep the overlap penalty", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"상자 안 전체를 확인했다.", "상자 내부 전체를 확인했다."},
			{"상자 안 전체를 확인했다.", "상자 전체를 확인했다."},
			{"창고 안 물건을 정리했다.", "창고 내부 물건을 정리했다."},
			{"벽에 못 세 개를 박았다.", "벽에 나사 세 개를 박았다."},
			{"벽에 못 세 개를 박았다.", "벽에 못 네 개를 박았다."},
			{"안전 점검을 마쳤다.", "점검을 마쳤다."},
			{"새 제안 검토를 마쳤다.", "새 검토를 마쳤다."},
			{"안내문을 게시했다.", "공지문을 게시했다."},
		} {
			t.Run(tt.a, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("short forms with a standalone predicate ending", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"업무를 안 합니다.", "업무를 합니다."},
			{"업무를 못 합니다.", "업무를 합니다."},
			{"업무를 안 합니까.", "업무를 합니까."},
			{"회의에 안 갔습니다.", "회의에 갔습니다."},
			{"숙제를 안 했다.", "숙제를 했다."},
			{"문을 안 열었다.", "문을 열었다."},
			{"보고서를 안 읽어요.", "보고서를 읽어요."},
			{"밥을 안 먹는다.", "밥을 먹는다."},
			{"일을 안 하고 쉰다.", "일을 하고 쉰다."},
			{"일을 안 해서 쉰다.", "일을 해서 쉰다."},
			{"서류를 안 보냈어요.", "서류를 보냈어요."},
			{"창문을 못 열었다.", "창문을 열었다."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("short forms with an ending that needs a matched deletion", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"학교에 안 간다.", "학교에 간다."},
			{"학교에 못 간다.", "학교에 간다."},
			{"집에 안 가요.", "집에 가요."},
			{"일찍 안 일어나요.", "일찍 일어나요."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("casual endings by matched deletion", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"학교에 안 가.", "학교에 가."},
			{"밥을 안 먹어.", "밥을 먹어."},
			{"학교에 못 가.", "학교에 가."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("attributive forms", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"수영을 못하는 사람이 있다.", "수영을 하는 사람이 있다."},
			{"일을 안 하는 사람이 있다.", "일을 하는 사람이 있다."},
			{"그는 못하는 게 없다.", "그는 하는 게 없다."},
			{"수영을 못할 사람이 있다.", "수영을 할 사람이 있다."},
			{"수영을 못한 사람이 있다.", "수영을 한 사람이 있다."},
			{"수영을 못하던 사람이 있다.", "수영을 하던 사람이 있다."},
			{"수영을 못했던 사람이 있다.", "수영을 했던 사람이 있다."},
			{"일을 안 할 사람이 있다.", "일을 할 사람이 있다."},
			{"일을 안 하던 사람이 있다.", "일을 하던 사람이 있다."},
			{"일을 안 했던 사람이 있다.", "일을 했던 사람이 있다."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("numerals and nouns stay lexical", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"벽에 못 세 개를 박았다.", "벽에 세 개를 박았다."},
			{"상자 안 한 개를 꺼냈다.", "상자 한 개를 꺼냈다."},
			{"방 안 의자에 앉았다.", "방 의자에 앉았다."},
			{"상자 안 전체를 확인했다.", "상자 전체를 확인했다."},
		} {
			t.Run(tt.a, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("casual ending kept on both sides", func(t *testing.T) {
		c.assertEquivalent(t, "학교에 안 가.", "학교에 안 가.")
	})

	t.Run("copula after the noun 안 keeps the overlap penalty", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"상자 안 내용이다.", "상자 내부 내용이다."},
			{"상자 안 물건입니다.", "상자 내부 물건입니다."},
			{"상자 안 내용이었다.", "상자 내부 내용이었다."},
			{"상자 안 의자였다.", "상자 내부 의자였다."},
			{"상자 안 물건입니까.", "상자 내부 물건입니까."},
			{"상자 안 물건이니까 둔다.", "상자 내부 물건이니까 둔다."},
			{"상자 안 내용이었었다.", "상자 내부 내용이었었다."},
			{"상자 안 의자였었다.", "상자 내부 의자였었다."},
			{"상자 안 물건이었습니다.", "상자 내부 물건이었습니다."},
			{"상자 안 의자였습니다.", "상자 내부 의자였습니다."},
			{"상자 안 물건이었습니까.", "상자 내부 물건이었습니까."},
			{"상자 안 의자였습니까.", "상자 내부 의자였습니까."},
			{"상자 안 물건이었었습니다.", "상자 내부 물건이었었습니다."},
			{"상자 안 의자였었습니다.", "상자 내부 의자였었습니다."},
			{"상자 안 내용이었어요.", "상자 내부 내용이었어요."},
			{"상자 안 의자였어요.", "상자 내부 의자였어요."},
			{"상자 안 내용이었었어요.", "상자 내부 내용이었었어요."},
			{"상자 안 의자였었어요.", "상자 내부 의자였었어요."},
			{"상자 안 선생님이십니다.", "상자 내부 선생님이십니다."},
			{"상자 안 선생님이십니까.", "상자 내부 선생님이십니까."},
			{"상자 안 선생님이셨습니다.", "상자 내부 선생님이셨습니다."},
			{"상자 안 선생님이셨어요.", "상자 내부 선생님이셨어요."},
			{"상자 안 물건이에요.", "상자 내부 물건이에요."},
			{"상자 안 의자예요.", "상자 내부 의자예요."},
			{"벽에 박힌 것은 못 상자였다.", "벽에 박힌 것은 나사 상자였다."},
		} {
			t.Run(tt.a, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("copula-shaped verbs need a matched deletion", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"글씨가 안 보입니다.", "글씨가 보입니다."},
			{"비용을 안 줄였다.", "비용을 줄였다."},
			{"아이에게 밥을 안 먹였다.", "아이에게 밥을 먹였다."},
			{"글씨가 안 보입니까.", "글씨가 보입니까."},
			{"글씨가 안 보이니까 크게 쓴다.", "글씨가 보이니까 크게 쓴다."},
			{"글씨가 못 보였다.", "글씨가 보였다."},
			{"줄을 안 이었다.", "줄을 이었다."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("하였 forms confirm by themselves", func(t *testing.T) {
		full, fullReversed, cutNegated, cutPlain := c.directions("숙제를 안 하였다.", "과제를 하였다.")
		assert.True(t, full, "full")
		assert.True(t, fullReversed, "full reversed")
		assert.True(t, cutNegated, "cut negated")
		assert.False(t, cutPlain, "cut affirmative")
		c.assertNegation(t, "숙제를 안 하였습니다.", "숙제를 하였습니다.")
	})

	t.Run("an unmatched ending keeps the overlap penalty", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"학교에 안 간다.", "학교에 다닌다."},
			{"학교에 안 간다.", "도서관으로 간다."},
			{"집에 안 가요.", "밖으로 가요."},
			{"집에 안 가요.", "집에 안 가요 정말."},
			{"학교에 안 간다.", "학교에 안 간다. 도서관에 간다."},
			{"상자 안 보인다.", "상자 내부 보인다."},
			// Accepted trade-off: an 이-stem verb without a matched deletion keeps the overlap penalty.
			{"글씨가 안 보입니다.", "글씨가 잘 보입니다."},
		} {
			t.Run(tt.a+"|"+tt.b, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("long forms and attached forms", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"문을 열지 못합니다.", "문을 엽니다."},
			{"문을 열지 못 합니다.", "문을 엽니다."},
			{"문을 열지 않습니다.", "문을 엽니다."},
			{"기록이 없습니다.", "기록이 있습니다."},
			{"노래를 못합니다.", "노래를 잘합니다."},
			{"노래를 못했다.", "노래를 잘했다."},
			{"저는 수영을 못해.", "저는 수영을 잘해."},
			{"수영 실력 못함.", "수영 실력 좋음."},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
		// An open stem without a further ending carries no predicate.
		c.assertEquivalent(t, "이 못한 사람이 왔다.", "이 사람이 왔다.")
		c.assertEquivalent(t, "그 못할 일이 남았다.", "그 일이 남았다.")
	})

	t.Run("marker and predicate must be adjacent", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"업무를 안, 합니다.", "업무를 합니다."},
			{"업무를 안 (합니다)", "업무를 (합니다)"},
			{"업무를 안 1건 합니다.", "업무를 1건 합니다."},
		} {
			c.assertEquivalent(t, tt.a, tt.b)
		}
		// A line break or paragraph break splits marker and predicate.
		for _, tt := range []struct{ name, negated, plain string }{
			{"line break", "업무를 안\n합니다.", "업무를 합니다."},
			{"paragraph break", "업무를 안\n\n합니다.", "업무를 합니다."},
			{"copula line break", "상자 안\n내용이다.", "상자 내용이다."},
		} {
			t.Run(tt.name, func(t *testing.T) {
				assert.False(t, meaningBearingViewDifference(c.lead+tt.negated+c.tail, c.lead+tt.plain+c.tail, false))
				assert.False(t, meaningBearingViewDifference(c.lead+tt.plain+c.tail, c.lead+tt.negated+c.tail, false))
			})
		}
		// An attached form is one word, so a line wrap before it keeps its meaning.
		assert.True(t, meaningBearingViewDifference(c.lead+"문을 열지\n못합니다."+c.tail, c.lead+"문을 엽니다."+c.tail, false))
	})

	t.Run("ingestion flattens a soft break but keeps a paragraph break", func(t *testing.T) {
		soft := textutil.NormalizeForIngest(c.lead + "업무를 안\n합니다." + c.tail)
		hard := textutil.NormalizeForIngest(c.lead + "업무를 안\n\n합니다." + c.tail)
		plain := textutil.NormalizeForIngest(c.lead + "업무를 합니다." + c.tail)
		require.Contains(t, soft, "안 합니다")
		require.Contains(t, hard, "안\n\n합니다")
		assert.True(t, meaningBearingDifference(sanitizeExcerpt(soft), sanitizeExcerpt(plain), false))
		assert.False(t, meaningBearingDifference(sanitizeExcerpt(hard), sanitizeExcerpt(plain), false))
	})

	t.Run("a clipped marker carries no predicate", func(t *testing.T) {
		assert.False(t, meaningBearingDifference(c.lead+"업무를 안", c.lead+"업무를 합니다.", true))
		assert.False(t, meaningBearingDifference(c.lead+"업무를 안", c.lead+"업무를 합니다.", false))
		assert.False(t, meaningBearingDifference(c.lead+"업무를 안 합", c.lead+"업무를 합니다.", true))
		assert.False(t, meaningBearingDifference(c.lead+"업무를 못", c.lead+"업무를", true))
	})

	t.Run("a match needs the same anchors around the deletion", func(t *testing.T) {
		// The plain verb appears, but not between the anchors of the negated one.
		a := c.text("학교에 안 간다.")
		b := c.text("도서관으로 간다.")
		assert.False(t, meaningBearingDifference(a, b, false))
		// The negated form is kept in both texts, so nothing was removed.
		keep := c.text("학교에 안 간다. 도서관에 간다.")
		assert.False(t, meaningBearingDifference(a, keep, false))
		// The same sentence with and without the marker is a negation.
		assert.True(t, meaningBearingDifference(a, c.text("학교에 간다."), false))
	})

	t.Run("repeated lexical and true forms", func(t *testing.T) {
		lexical := strings.Repeat("상자 안 전체를 확인했다. ", 24)
		c.assertEquivalent(t, lexical, strings.ReplaceAll(lexical, "안 ", "내부 "))
		c.assertNegation(t, lexical+"업무를 안 합니다.", lexical+"업무를 합니다.")
	})

	t.Run("decomposed Hangul", func(t *testing.T) {
		nfd := func(s string) string { return norm.NFD.String(s) }
		c.assertEquivalent(t, nfd("상자 안 전체를 확인했다."), nfd("상자 내부 전체를 확인했다."))
		c.assertEquivalent(t, nfd("상자 안 내용이다."), nfd("상자 내부 내용이다."))
		c.assertNegation(t, nfd("업무를 안 합니다."), nfd("업무를 합니다."))
		c.assertNegation(t, nfd("학교에 안 간다."), "학교에 간다.")
	})

	t.Run("occurrence cap", func(t *testing.T) {
		for _, n := range []int{16, 17} {
			t.Run(fmt.Sprint(n), func(t *testing.T) {
				var negated, plain strings.Builder
				for i := range n {
					fmt.Fprintf(&negated, "구역%d에 안 간다. ", i)
					if i == n-1 {
						fmt.Fprintf(&plain, "구역%d에 간다. ", i)
						continue
					}
					fmt.Fprintf(&plain, "구역%d에 안 간다. ", i)
				}
				// Only the sixteenth occurrence is examined: the one removed
				// after it never overrides.
				assert.Equal(t, n == 16, meaningBearingDifference(negated.String(), plain.String(), false), "full")
			})
		}
		t.Run("copula slots 15", func(t *testing.T) {
			prefix := strings.Repeat("상자 안 내용이다. ", 15)
			c.assertNegation(t, prefix+"학교에 안 간다.", prefix+"학교에 간다.")
		})
		t.Run("copula slots 16", func(t *testing.T) {
			prefix := strings.Repeat("상자 안 내용이다. ", 16)
			c.assertEquivalent(t, prefix+"학교에 안 간다.", prefix+"학교에 간다.")
		})
	})
}

func TestKoreanCasualEnding(t *testing.T) {
	for _, tt := range []struct {
		r    rune
		want bool
	}{
		{'가', true},
		{'개', true},
		{'어', true},
		{'여', true},
		{'와', true},
		{'왜', true},
		{'워', true},
		// 다 has medial ㅏ without a final consonant; it already counts via
		// the existing -다 rule for multi-syllable predicates.
		{'다', true},
		{'세', false},
		{'네', false},
		{'에', false},
		{'각', false},
		{'a', false},
	} {
		t.Run(string(tt.r), func(t *testing.T) {
			assert.Equal(t, tt.want, koreanCasualEnding(tt.r))
		})
	}
}

func TestKoreanHaAttributive(t *testing.T) {
	for _, tt := range []struct {
		word string
		want bool
	}{
		{"하는", true},
		{"할", true},
		{"하던", true},
		{"했던", true},
		{"한", false},
		{"하다", false},
		{"하고", false},
		{"", false},
	} {
		t.Run(tt.word, func(t *testing.T) {
			assert.Equal(t, tt.want, koreanHaAttributive([]rune(tt.word)))
		})
	}
}

func TestKoreanCopulaShapes(t *testing.T) {
	for i, a := range koreanCopulaShapes {
		for j, b := range koreanCopulaShapes {
			if i != j {
				assert.False(t, hasRuneSuffix(a, b), "%q is a suffix of %q", string(b), string(a))
			}
		}
		matchedEnding := false
		for _, ending := range koreanPredicateEndings {
			if hasRuneSuffix(a, ending) {
				matchedEnding = true
				break
			}
		}
		assert.True(t, matchedEnding, "%q does not end in a koreanPredicateEndings entry", string(a))
	}

	for _, tt := range []struct {
		word string
		want bool
	}{
		{"내용이다", true},
		{"물건입니다", true},
		{"의자였다", true},
		{"보였다", true},
		{"이었다", true},
		{"하였다", false},
		{"하였습니다", false},
		{"했다", false},
		{"갔습니다", false},
		{"합니다", false},
		{"물건이에요", false},
		{"다", false},
		{"", false},
	} {
		t.Run(tt.word, func(t *testing.T) {
			assert.Equal(t, tt.want, koreanCopulaShaped([]rune(tt.word)))
		})
	}
}

func TestJapanesePredicateNegation(t *testing.T) {
	c := japanesePair

	t.Run("lexical forms keep the overlap penalty", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"資料を捨てるのはもったいない。", "資料を捨てるのは惜しい。"},
			{"資料を捨てるのは勿体ない。", "資料を捨てるのは惜しい。"},
			{"彼の生活はだらしない。", "彼の生活は乱れている。"},
			{"その道は危ない。", "その道は危険だ。"},
			{"数が少ない。", "数が限られる。"},
			{"とんでもない話だ。", "ひどい話だ。"},
			{"それはつまらない話だ。", "それは退屈な話だ。"},
			{"仕方ない結果だ。", "避けられない結果だ。"},
			{"対象は3ないし5の項目です。", "対象は3から5の項目です。"},
			{"対象は３ないし５の項目です。", "対象は3から5の項目です。"},
		} {
			t.Run(tt.a, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("a lexical form is not paired with a similar ending", func(t *testing.T) {
		// Even when the other text ends with a plausible counterpart, the
		// listed lexical forms are never read as an inflection.
		for _, tt := range []struct{ a, b string }{
			{"資料を捨てるのはもったいない。", "資料を捨てるのはもったいる。"},
			{"彼の生活はだらしない。", "彼の生活はだらする。"},
			{"彼の話はとんでもない。", "彼の話はとんでもる。"},
		} {
			c.assertEquivalent(t, tt.a, tt.b)
		}
	})

	t.Run("godan verbs and plain stems", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼は毎朝行かない。", "彼は毎朝行く。"},
			{"彼はいかない。", "彼はいく。"},
			{"彼は去かない。", "彼は去く。"},
			{"彼は川で泳がない。", "彼は川で泳ぐ。"},
			{"彼は何も話さない。", "彼は何も話す。"},
			{"彼は席で待たない。", "彼は席で待つ。"},
			{"魚は水槽で死なない。", "魚は水槽で死ぬ。"},
			{"彼は夜に遊ばない。", "彼は夜に遊ぶ。"},
			{"彼は本を読まない。", "彼は本を読む。"},
			{"彼は荷物を取らない。", "彼は荷物を取る。"},
			{"彼は本を買わない。", "彼は本を買う。"},
			{"彼は鍵を見ない。", "彼は鍵を見る。"},
			{"彼は肉を食べない。", "彼は肉を食べる。"},
			{"客は店に来ない。", "客は店に来る。"},
			{"書類は提出できない。", "書類は提出できる。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("irregular and copular endings", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼は毎日運動しない。", "彼は毎日運動する。"},
			{"犬は家に帰ってこない。", "犬は家に帰ってくる。"},
			{"この部屋は広くない。", "この部屋は広い。"},
			{"彼は学生ではない。", "彼は学生だ。"},
			{"彼は学生ではない。", "彼は学生です。"},
			{"彼は学生ではない。", "彼は学生である。"},
			{"彼は学生でない。", "彼は学生だ。"},
			{"彼は学生じゃない。", "彼は学生です。"},
			{"無線端末が必要ない期間は交換する。", "無線端末が必要な期間は交換する。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("existential ない and ある", func(t *testing.T) {
		// The predicate itself is negated, so ある is the counterpart at the same
		// position: after a particle, after a Han noun, and as the third
		// alternative after 必要.
		for _, tt := range []struct{ negated, plain string }{
			{"倉庫に在庫がない。", "倉庫に在庫がある。"},
			{"変更の必要はない。", "変更の必要はある。"},
			{"資料は手元にない。", "資料は手元にある。"},
			{"この設定で問題ない。", "この設定で問題ある。"},
			{"結果と関係ない。", "結果と関係ある。"},
			{"その案には意味がない。", "その案には意味がある。"},
			{"変更が必要ない。", "変更が必要ある。"},
			{"その案には意味もない。", "その案には意味もある。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
		c.assertNegation(t, "無線端末が必要ない期間は交換する。", "無線端末が必要な期間は交換する。")
		c.assertEquivalent(t, "在庫がない。", "在庫が少ない。")
	})

	t.Run("polite negation", func(t *testing.T) {
		c.assertNegation(t, "備品は貸し出しません。", "備品は貸し出します。")
		c.assertEquivalent(t, "備品は貸し出しません。", "備品は貸し出しません。")
	})

	t.Run("polite counterparts", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼は行かない。", "彼は行きます。"},
			{"彼は行かないです。", "彼は行きます。"},
			{"彼はいかないです。", "彼はいきます。"},
			{"彼は去かないです。", "彼は去きます。"},
			{"在庫がないです。", "在庫があります。"},
			{"この設定で問題ないです。", "この設定で問題あります。"},
			{"彼は毎日運動しないです。", "彼は毎日運動します。"},
			{"客は店に来ないです。", "客は店に来ます。"},
			{"犬は家に帰ってこないです。", "犬は家に帰ってきます。"},
			{"彼は鍵を見ないです。", "彼は鍵を見ます。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("te form counterparts", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼は見ないで帰る。", "彼は見て帰る。"},
			{"彼は書かないで帰る。", "彼は書いて帰る。"},
			{"彼は聞かないで帰る。", "彼は聞いて帰る。"},
			{"彼は行かないで帰る。", "彼は行って帰る。"},
			{"彼はいかないで帰る。", "彼はいって帰る。"},
			{"荷物を置いていかないで帰る。", "荷物を置いていって帰る。"},
			{"計画がうまくいかないで終わる。", "計画がうまくいって終わる。"},
			{"彼は逝かないで残る。", "彼は逝って残る。"},
			{"彼は往かないで帰る。", "彼は往って帰る。"},
			{"彼は去かないで残る。", "彼は去って残る。"},
			{"軍は征かないで待つ。", "軍は征って待つ。"},
			{"彼は參かないで帰る。", "彼は參って帰る。"},
			{"彼は達かないで戻る。", "彼は達って戻る。"},
			{"彼はきかないで帰る。", "彼はきいて帰る。"},
			{"彼はゆかないで帰る。", "彼はゆいて帰る。"},
			{"彼は泳がないで帰る。", "彼は泳いで帰る。"},
			{"彼は話さないで帰る。", "彼は話して帰る。"},
			{"彼は待たないで帰る。", "彼は待って帰る。"},
			{"魚は死なないで残る。", "魚は死んで残る。"},
			{"彼は遊ばないで帰る。", "彼は遊んで帰る。"},
			{"彼は本を読まないで帰る。", "彼は本を読んで帰る。"},
			{"彼は買わないで帰る。", "彼は買って帰る。"},
			{"彼は何もしないで帰る。", "彼は何もして帰る。"},
			{"客は店に来ないで帰る。", "客は店に来て帰る。"},
			{"犬は帰ってこないで待つ。", "犬は帰ってきて待つ。"},
			{"機械に触らないでください。", "機械に触ってください。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("both te forms for いく and its kanji spellings", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼はいかないで帰る。", "彼はいいて帰る。"},
			{"彼は逝かないで残る。", "彼は逝いて残る。"},
			{"彼は往かないで帰る。", "彼は往いて帰る。"},
			{"彼は去かないで残る。", "彼は去いて残る。"},
			{"軍は征かないで待つ。", "軍は征いて待つ。"},
			{"彼は參かないで帰る。", "彼は參いて帰る。"},
			{"彼は達かないで戻る。", "彼は達いて戻る。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("good counterpart", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"結果はよくない。", "結果はいい。"},
			{"結果はよくないです。", "結果はいいです。"},
		} {
			t.Run(tt.negated, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("copula polite", func(t *testing.T) {
		for _, tt := range []struct{ negated, plain string }{
			{"彼は学生ではないです。", "彼は学生だ。"},
			{"彼は学生ではないです。", "彼は学生です。"},
			{"彼は学生じゃないです。", "彼は学生です。"},
			{"彼は学生でないです。", "彼は学生である。"},
		} {
			t.Run(tt.negated+"|"+tt.plain, func(t *testing.T) { c.assertNegation(t, tt.negated, tt.plain) })
		}
	})

	t.Run("conjecture keeps plain counterparts", func(t *testing.T) {
		c.assertNegation(t, "客は店に来ないでしょう。", "客は店に来るでしょう。")
	})

	t.Run("wrong te forms", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"彼は書かないで帰る。", "彼は書きて帰る。"},
			{"彼は書かないで帰る。", "彼は書って帰る。"},
			{"彼は聞かないで帰る。", "彼は聞って帰る。"},
			{"彼はきかないで帰る。", "彼はきって帰る。"},
			{"彼はゆかないで帰る。", "彼はゆって帰る。"},
			{"彼は生かないで残る。", "彼は生って残る。"},
			{"彼は参かないで帰る。", "彼は参って帰る。"},
			{"彼は行かないで帰る。", "彼は行いて帰る。"},
		} {
			t.Run(tt.a+"|"+tt.b, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("unrelated polite verb", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"彼は行かない。", "彼は話します。"},
			{"彼は行かないです。", "彼女は夕方に行きます。"},
		} {
			t.Run(tt.a+"|"+tt.b, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("lexical forms stay lexical", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"資料を捨てるのはもったいないです。", "資料を捨てるのは惜しいです。"},
			{"それはつまらないです。", "それは退屈です。"},
		} {
			t.Run(tt.a+"|"+tt.b, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("identical te form", func(t *testing.T) {
		c.assertEquivalent(t, "彼は見ないで帰る。", "彼は見ないで帰る。")
	})

	t.Run("unpaired and unsupported endings keep the penalty", func(t *testing.T) {
		for _, tt := range []struct{ a, b string }{
			{"彼は行かない。", "彼は話す。"},
			{"彼は知んない。", "彼は知る。"},
			{"彼は行かない。", "彼女は夕方に行く。"},
		} {
			t.Run(tt.a+"|"+tt.b, func(t *testing.T) { c.assertEquivalent(t, tt.a, tt.b) })
		}
	})

	t.Run("a same verb with different anchors is no match", func(t *testing.T) {
		a := c.text("彼は行かない。")
		assert.False(t, meaningBearingDifference(a, c.text("彼女は夕方に行く。"), false))
		assert.True(t, meaningBearingDifference(a, c.text("彼は行く。"), false))
	})

	t.Run("halfwidth mixed text", func(t *testing.T) {
		c.assertNegation(t, "ｶﾀﾛｸﾞを見ない。", "ｶﾀﾛｸﾞを見る。")
		c.assertNegation(t, "ｱﾌﾟﾘを起動できない。", "ｱﾌﾟﾘを起動できる。")
		c.assertEquivalent(t, "ｶﾀﾛｸﾞは危ない。", "カタログは危険だ。")
	})

	t.Run("boundaries", func(t *testing.T) {
		difference := meaningBearingViewDifference
		// A window shortened by a line start needs the same start in the other text.
		assert.True(t, difference("彼は\n来ない", "彼は\n来る", false))
		assert.False(t, difference("彼は\n来ない", "彼は 来る", false))
		assert.False(t, difference("彼は 来ない", "彼は\n来る", false))
		// A window never crosses a line break.
		assert.False(t, difference("彼は\n来ない。次へ", "彼は来る。次へ", false))
		assert.False(t, difference("彼は来ない。次へ", "彼は\n来る。次へ", false))
		assert.True(t, difference("彼は来ない\n次へ", "彼は来る\n次へ", false))
		assert.False(t, difference("彼は来ない\n次へ", "彼は来る 次へ", false))
		// Two empty windows share no text.
		assert.False(t, difference("彼は\nしない", "彼は\nする", false))
		assert.False(t, difference("しない", "する", false))
		assert.False(t, difference("しない\n", "する\n", false))
		// Punctuation ends the match.
		assert.False(t, difference("彼は来ない、次へ", "彼は来る。次へ", false))
		// Hiragana い at the start of the text or after a line break stays on one line.
		assert.True(t, difference("いかないで帰る。", "いって帰る。", false))
		assert.True(t, difference("いって帰る。", "いかないで帰る。", false))
		assert.True(t, difference("いかないで帰る。", "いって帰る。次へ", true))
		assert.False(t, difference("いって帰る。", "いかないで帰る。次へ", true))
		assert.True(t, difference("前\nいかないで帰る。", "前\nいって帰る。", false))
		assert.True(t, difference("前\nいって帰る。", "前\nいかないで帰る。", false))
		assert.False(t, difference("前\nいかないで帰る。", "前 いって帰る。", false))
		assert.False(t, difference("前 いかないで帰る。", "前\nいって帰る。", false))
	})

	t.Run("a negator kept in both texts is not an edit", func(t *testing.T) {
		kept := c.text("彼は行かない。")
		assert.False(t, meaningBearingDifference(kept, kept+c.extra, false))
		assert.False(t, meaningBearingDifference(kept, kept+c.extra, true))
		assert.False(t, meaningBearingDifference(kept+c.extra, kept, true))
	})

	t.Run("cut candidates", func(t *testing.T) {
		negated := c.text("彼は行かない。")
		plain := c.text("彼は行く。")
		assert.True(t, meaningBearingDifference(negated, plain+c.extra, true))
		assert.False(t, meaningBearingDifference(plain, negated+c.extra, true))
		// The cut removes the text after the negator, so no window is left.
		assert.False(t, meaningBearingDifference(c.lead+"彼は行かない", c.lead+"彼は行く。"+c.tail, true))
	})

	t.Run("occurrence cap", func(t *testing.T) {
		for _, n := range []int{16, 17} {
			t.Run(fmt.Sprint(n), func(t *testing.T) {
				var negated, plain strings.Builder
				for i := range n {
					fmt.Fprintf(&negated, "区画%dには行かない。", i)
					if i == n-1 {
						fmt.Fprintf(&plain, "区画%dには行く。", i)
						continue
					}
					fmt.Fprintf(&plain, "区画%dには行かない。", i)
				}
				assert.Equal(t, n == 16, meaningBearingDifference(negated.String(), plain.String(), false), "full")
			})
		}
	})
}

func TestJapaneseNaiRewriteCap(t *testing.T) {
	type suffixKind int
	const (
		kindPlain suffixKind = iota
		kindPolite
		kindTe
	)
	suffixes := []struct {
		text string
		kind suffixKind
	}{
		{"ない。", kindPlain},
		{"ないです。", kindPolite},
		{"ないで帰る。", kindTe},
		{"ないでしょう。", kindPlain},
		{"ないで", kindTe},
	}

	godan := func(dict, stem, te string) (plain, polite, teForms []string) {
		return []string{dict, stem + "ます", "ある", "あります"},
			[]string{stem + "ます", "あります"},
			[]string{te, "ある", "あります"}
	}
	vowelPlain := []string{"る", "ます", "ある", "あります"}
	vowelPolite := []string{"ます", "あります"}
	vowelTe := []string{"て", "ある", "あります"}
	copula := []string{"だ", "です", "である"}

	type stemCase struct {
		stem   string
		plain  []string
		polite []string
		te     []string
	}
	godanCase := func(stem, dict, masuStem, te string) stemCase {
		p, po, tForms := godan(dict, masuStem, te)
		return stemCase{stem: stem, plain: p, polite: po, te: tForms}
	}
	dualTeGodanCase := func(stem, dict, masuStem, irregularTe, regularTe string) stemCase {
		p, po, _ := godan(dict, masuStem, regularTe)
		return stemCase{stem: stem, plain: p, polite: po, te: []string{irregularTe, regularTe, "ある", "あります"}}
	}

	cases := []stemCase{
		godanCase("書か", "く", "き", "いて"),
		godanCase("行か", "く", "き", "って"),
		dualTeGodanCase("いか", "く", "き", "って", "いて"),
		dualTeGodanCase("逝か", "く", "き", "って", "いて"),
		dualTeGodanCase("往か", "く", "き", "って", "いて"),
		dualTeGodanCase("去か", "く", "き", "って", "いて"),
		dualTeGodanCase("征か", "く", "き", "って", "いて"),
		dualTeGodanCase("參か", "く", "き", "って", "いて"),
		dualTeGodanCase("達か", "く", "き", "って", "いて"),
		godanCase("泳が", "ぐ", "ぎ", "いで"),
		godanCase("話さ", "す", "し", "して"),
		godanCase("待た", "つ", "ち", "って"),
		godanCase("死な", "ぬ", "に", "んで"),
		godanCase("遊ば", "ぶ", "び", "んで"),
		godanCase("読ま", "む", "み", "んで"),
		godanCase("取ら", "る", "り", "って"),
		godanCase("買わ", "う", "い", "って"),
		{stem: "し", plain: []string{"する", "します"}, polite: []string{"します"}, te: []string{"して"}},
		{stem: "こ", plain: []string{"くる", "きます"}, polite: []string{"きます"}, te: []string{"きて"}},
		{stem: "見", plain: vowelPlain, polite: vowelPolite, te: vowelTe},
		{stem: "でき", plain: vowelPlain, polite: vowelPolite, te: vowelTe},
		{stem: "食べ", plain: vowelPlain, polite: vowelPolite, te: vowelTe},
		{stem: "では", plain: copula, polite: copula, te: copula},
		{stem: "じゃ", plain: copula, polite: copula, te: copula},
		{stem: "で", plain: copula, polite: copula, te: copula},
		{stem: "よく", plain: []string{"い", "いい", "ある", "あります"}, polite: []string{"い", "いい", "あります"}, te: []string{"い", "いい", "ある", "あります"}},
		{stem: "広く", plain: []string{"い", "ある", "あります"}, polite: []string{"い", "あります"}, te: []string{"い", "ある", "あります"}},
		{stem: "必要", plain: []string{"る", "ます", "な", "ある", "あります"}, polite: vowelPolite, te: []string{"て", "な", "ある", "あります"}},
		{stem: "不要", plain: []string{"る", "ます", "な", "ある", "あります"}, polite: vowelPolite, te: []string{"て", "な", "ある", "あります"}},
		godanCase("か", "く", "き", "いて"),
		godanCase("が", "ぐ", "ぎ", "いで"),
		{stem: "は", plain: []string{"ある", "あります"}, polite: []string{"あります"}, te: []string{"ある", "あります"}},
		{stem: "も", plain: []string{"ある", "あります"}, polite: []string{"あります"}, te: []string{"ある", "あります"}},
	}

	maxSeen, ran := 0, 0
	for _, tc := range cases {
		for _, suffix := range suffixes {
			s := tc.stem + suffix.text
			var want []string
			switch suffix.kind {
			case kindPlain:
				want = tc.plain
			case kindPolite:
				want = tc.polite
			case kindTe:
				want = tc.te
			}
			t.Run(s, func(t *testing.T) {
				ran++
				runes := []rune(s)
				idx := -1
				for i := 1; i+1 < len(runes); i++ {
					if runes[i] == 'な' && runes[i+1] == 'い' {
						idx = i
						break
					}
				}
				require.Greater(t, idx, 0, s)
				rewrites, n, total := japaneseNaiRewrites(runes, idx)
				if total > maxSeen {
					maxSeen = total
				}
				assert.LessOrEqual(t, total, maxNegatorAlternatives, "%s produced %d rewrites, exceeding cap %d", s, total, maxNegatorAlternatives)
				assert.Equal(t, total, n, "%s truncated from %d to %d rewrites", s, total, n)
				got := make([]string, n)
				for i := range n {
					got[i] = rewrites[i].text
				}
				assert.ElementsMatch(t, want, got)
			})
		}
	}
	if ran == len(cases)*len(suffixes) {
		assert.Equal(t, maxNegatorAlternatives, maxSeen, "maxNegatorAlternatives should match the largest rewrite set")
	}
}

func TestDiverseSelectionDenseNegatorEvidence(t *testing.T) {
	for _, tt := range []struct {
		name                                   string
		c                                      densePairContext
		first, lexical, negated, complementary string
	}{
		{
			name:          "korean",
			c:             koreanPair,
			first:         "상자 안 전체를 확인했다. 업무를 합니다.",
			lexical:       "상자 내부 전체를 확인했다. 업무를 합니다.",
			negated:       "상자 안 전체를 확인했다. 업무를 안 합니다.",
			complementary: "철도 배송에는 서명된 수령증이 필요합니다.",
		},
		{
			name:          "japanese",
			c:             japanesePair,
			first:         "資料を捨てるのはもったいない。この書類は提出できる。",
			lexical:       "資料を捨てるのは惜しい。この書類は提出できる。",
			negated:       "資料を捨てるのはもったいない。この書類は提出できない。",
			complementary: "鉄道便の配送には署名入りの受領書が必要です。",
		},
		{
			name:          "korean casual",
			c:             koreanPair,
			first:         "상자 안 전체를 확인했다. 학교에 가.",
			lexical:       "상자 내부 전체를 확인했다. 학교에 가.",
			negated:       "상자 안 전체를 확인했다. 학교에 안 가.",
			complementary: "철도 배송에는 서명된 수령증이 필요합니다.",
		},
		{
			name:          "korean copula",
			c:             koreanPair,
			first:         "상자 안 내용이다. 글씨가 보입니다.",
			lexical:       "상자 내부 내용이다. 글씨가 보입니다.",
			negated:       "상자 안 내용이다. 글씨가 안 보입니다.",
			complementary: "철도 배송에는 서명된 수령증이 필요합니다.",
		},
		{
			name:          "japanese polite",
			c:             japanesePair,
			first:         "資料を捨てるのはもったいないです。彼は行きます。",
			lexical:       "資料を捨てるのは惜しいです。彼は行きます。",
			negated:       "資料を捨てるのはもったいないです。彼は行かないです。",
			complementary: "鉄道便の配送には署名入りの受領書が必要です。",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chunks := func(variant string) []domain.ScoredChunk {
				return []domain.ScoredChunk{
					{Chunk: domain.Chunk{ID: "first", DocumentID: "doc-a", Text: textutil.NormalizeForIngest(tt.c.lead + tt.first + tt.c.tail)}, Score: .99},
					{Chunk: domain.Chunk{ID: "variant", DocumentID: "doc-b", Text: textutil.NormalizeForIngest(tt.c.lead + variant + tt.c.tail)}, Score: .95},
					{Chunk: domain.Chunk{ID: "other", DocumentID: "doc-c", Text: tt.complementary}, Score: .70},
				}
			}
			ids := func(ctx context.Context, in []domain.ScoredChunk, policy string) ([]domain.ChunkID, error) {
				selected, _, err := trimChunksForSynthesis(ctx, in, 1000, .55, policy, nil)
				out := make([]domain.ChunkID, len(selected))
				for i, s := range selected {
					out[i] = s.Chunk.ID
				}
				return out, err
			}
			wantLexical := []domain.ChunkID{"first", "other", "variant"}
			wantNegated := []domain.ChunkID{"first", "variant", "other"}

			// Both variants sit above the overlap threshold, so only the
			// meaning-bearing check can lift the penalty.
			first := extractContextShingles(sanitizeExcerpt(tt.c.lead + tt.first + tt.c.tail))
			for _, variant := range []string{tt.lexical, tt.negated} {
				covered := make(map[uint64]struct{}, len(first))
				for _, h := range first {
					covered[h] = struct{}{}
				}
				shingles := extractContextShingles(sanitizeExcerpt(tt.c.lead + variant + tt.c.tail))
				shared := 0
				for _, h := range shingles {
					if _, ok := covered[h]; ok {
						shared++
					}
				}
				require.GreaterOrEqual(t, float64(shared)/float64(len(shingles)), meaningBearingOverlapThreshold, variant)
			}

			got, err := ids(t.Context(), chunks(tt.lexical), config.SynthesisContextPolicyDiverse)
			require.NoError(t, err)
			assert.Equal(t, wantLexical, got, "lexical paraphrase yields to the complementary passage")
			got, err = ids(t.Context(), chunks(tt.negated), config.SynthesisContextPolicyDiverse)
			require.NoError(t, err)
			assert.Equal(t, wantNegated, got, "true negation is kept")

			// Ranked selection keeps the rank order for both inputs.
			for _, variant := range []string{tt.lexical, tt.negated} {
				got, err = ids(t.Context(), chunks(variant), config.SynthesisContextPolicyRanked)
				require.NoError(t, err)
				assert.Equal(t, wantNegated, got, "ranked")
			}

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			_, err = ids(canceled, chunks(tt.negated), config.SynthesisContextPolicyDiverse)
			require.ErrorIs(t, err, context.Canceled)

			// Repeated and concurrent selections share no state.
			var wg sync.WaitGroup
			for i := range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					variant, want := tt.lexical, wantLexical
					if i%2 == 1 {
						variant, want = tt.negated, wantNegated
					}
					for range 4 {
						got, err := ids(t.Context(), chunks(variant), config.SynthesisContextPolicyDiverse)
						assert.NoError(t, err)
						assert.Equal(t, want, got)
					}
				}()
			}
			wg.Wait()
		})
	}
}

// BenchmarkDenseNegatorOccurrences compares bodies that fill the occurrence
// cap with ambiguous endings. Doubling the body must not double the work more
// than the cap allows.
func BenchmarkDenseNegatorOccurrences(b *testing.B) {
	for _, tt := range []struct {
		name, negated, plain string
	}{
		{"korean", "구역%d에 안 간다. ", "구역%d에 간다. "},
		{"japanese", "区画%dには行かない。", "区画%dには行く。"},
	} {
		for _, n := range []int{16, 32} {
			var negated, plain strings.Builder
			for i := range n {
				fmt.Fprintf(&negated, tt.negated, i)
				fmt.Fprintf(&plain, tt.plain, i)
			}
			b.Run(fmt.Sprintf("%s/%d", tt.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					meaningBearingDifference(negated.String(), plain.String(), false)
				}
			})
		}
	}
}
