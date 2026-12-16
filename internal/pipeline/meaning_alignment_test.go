package pipeline

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestAlignedEditBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name, candidate, excerpt string
		want                     bool
	}{
		{"han at start", "不予批准", "予批准", true},
		{"han at position one", "甲不予批准", "甲予批准", true},
		{"han at end", "设备均可用非", "设备均可用", true},
		{"katakana width folding", "端末ﾒﾓ不許可一覧", "端末メモ許可一覧", true},
		{"han at start with up to three replacement runes", "不予批准", "应该能予批准", true},
		{"han at start with four replacement runes", "不予批准", "按规定应予批准", false},
		{"short left anchor must match prefix", "甲不予批准", "乙甲予批准", false},
		{"short right anchor must match suffix", "已否决不准", "已否决准入", false},
		{"number at start", "50 staff attended", "45 staff attended", true},
		{"number at end", "The limit is 20", "The limit is 10", true},
		{"number with no shared boundary", "50 timber pallets", "45 chemical drums", false},
		{"short bodies", "甲不乙", "甲乙", true},
		{"no shared anchors", "50", "45", false},
		{"empty bodies", "", "", false},
		{"empty excerpt", "不", "", false},
		{"spaces", "  \t", "  ", false},
		{"format controls", "\u200b\u200d", "\ufeff", false},
		{"term in a short body", "no", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, meaningBearingDifference(tt.candidate, tt.excerpt, false))
		})
	}
}

func TestIncidentalNumbers(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"Page: #3 of 10", "Page: #4 of 10", false},
		{"Page: #3 of 10 total change", "Page: #3 of 12 total change", true},
		{"Pages 3/10", "Pages 4/12", false},
		{"Página 3 de 10", "Página 4 de 10", false},
		{"Páginas 3 de 10", "Páginas 4 de 10", false},
		{"Pág. 3 de 10", "Pág. 4 de 10", false},
		{"Pag. 3 di 10", "Pag. 4 di 10", false},
		{"Pagina 3 di 10", "Pagina 4 di 10", false},
		{"Pagine 3 di 10", "Pagine 4 di 10", false},
		{"Seite 3 von 10", "Seite 4 von 10", true},
		{"Seiten 3 von 10", "Seiten 4 von 10", true},
		{"S. 3 von 10", "S. 4 von 10", false},
		{"Page 3 sur 10", "Page 4 sur 10", false},
		{"P. 3", "P. 4", false},
		{"PP. 3", "PP. 4", false},
		{"Pg. 3", "Pg. 4", false},
		{"ＰＡＧＥ ３", "ＰＡＧＥ ４", false},
		{"第3页", "第4页", false},
		{"第3頁", "第4頁", false},
		{"第3ページ", "第4ページ", false},
		{"제3쪽", "제4쪽", false},
		{"제3페이지", "제4페이지", false},
		{"3ページ目", "4ページ目", false},
		{"3 頁", "4 頁", true},
		{"3 ページ", "4 ページ", true},
		{"3페이지", "4페이지", true},
		{"3쪽", "4쪽", true},
		{"- 3 -", "- 4 -", true},
		{"– 3 –", "– 4 –", true},
		{"— 3 —", "— 4 —", true},
		{"— 3 -", "— 4 -", true},
		{"© 2025", "© 2024", false},
		{"(C) 2025", "(C) 2024", true},
		{"Copyright (C) 2025", "Copyright (C) 2024", false},
		{"Copyright 2020-2025", "Copyright 2020-2024", false},
		{"Homepage 3", "Homepage 4", true},
		{"Section 3 of 10", "Section 3 of 12", true},
	} {
		t.Run(tt.a, func(t *testing.T) {
			const prefix = "Meeting minutes follow the agenda. "
			const suffix = " | records office"
			require.Equal(t, tt.want, meaningBearingDifference(prefix+tt.a+suffix, prefix+tt.b+suffix, false))
		})
	}
}

func TestMeaningBearingCaps(t *testing.T) {
	const unrelated = "Agenda will be shared at the morning meeting."
	for _, n := range []int{16, 17} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var months strings.Builder
			for i := range n {
				fmt.Fprintf(&months, "库存登记记录设备 %d 台，已及时提交。", 80+i)
			}
			require.Equal(t, n > 16, meaningBearingDifference(months.String(), unrelated, true))
			require.Equal(t, n > 16, meaningBearingDifference(strings.Repeat("非常感谢您的帮助。", n), unrelated, true))
			require.False(t, meaningBearingDifference(strings.Repeat("Page 3. ", n), unrelated, true))
			require.False(t, meaningBearingDifference(unrelated, months.String(), true))
		})
	}
}

func FuzzMeaningBearingDifference(f *testing.F) {
	f.Add("", "", false)
	const koreanLead, japaneseLead = "위원회는 등록된 직원의 원격 근무 요청을 검토합니다. ", "総務部は申請書と機器管理同意書を毎週確認します。"
	f.Add(koreanLead+"상자 안 전체를 확인했다.", koreanLead+"상자 내부 전체를 확인했다.", false)
	f.Add(koreanLead+"상자 내부 전체를 확인했다.", koreanLead+"상자 안 전체를 확인했다.", true)
	f.Add(japaneseLead+"資料を捨てるのはもったいない。", japaneseLead+"資料を捨てるのは惜しい。", false)
	f.Add(japaneseLead+"資料を捨てるのは惜しい。", japaneseLead+"資料を捨てるのはもったいない。", true)
	f.Add(koreanLead+"학교에 안 간다. 다음", koreanLead+"학교에 간다. 다음", false)
	f.Add("업무를 안\n합니다.", "업무를 \xff합니다.", true)
	f.Add("상자 안 \xff확인했다", "상자 \xed\xa0\x80 확인했다", false)
	f.Add("彼は\n来ない", "彼は\n来る", false)
	f.Add("彼は\u2029来ない。", "彼は 来る。", true)
	f.Add(strings.Repeat("안 간다 ", 40), strings.Repeat("간다 ", 40), false)
	f.Add(strings.Repeat("行かない。", 40), strings.Repeat("行く。", 40), true)
	f.Add(strings.Repeat("な", 2000)+"い", strings.Repeat("あ", 2000)+"ない", false)
	f.Add(strings.Repeat("못", 1500), strings.Repeat("못 합니다 ", 30), false)
	f.Add(strings.Repeat("안", 1500)+" 합니다", strings.Repeat("한", 1500)+" 합니다", true)
	f.Add("ｶﾀﾛｸﾞを見ない。\xff", "カタログを見る。\xe3\x81", false)
	f.Add("已登记人员不获批准。", "已登记人员获批准。", false)
	f.Add("Contract expires on 2026-03-15.", "Contract expires on 2026-04-15.", true)
	f.Add("賛成しない。 \u200b Page 3.", "賛成する。 Page 2.", false)
	f.Add("Ⅷ ５０ \xff", "50", true)
	f.Add("The U.\nS. 48 states reported damaged pallets.", "The U.\nS. 49 states reported damaged pallets.", false)
	f.Add("See Appendix A.\np. 12 lists the totals.", "See Appendix A.\np. 13 lists the totals.", true)
	f.Add("Section 4.2 requires signoff. Appendix 5.1 remains in force.", "Section 5.1 requires signoff. Appendix 4.2 remains in force.", false)
	f.Add("Row 4.2 applies. Row 5.1 applies. Row 4.2 applies.", "Row 5.1 applies. Row 4.2 applies. Row 5.1 applies.", true)
	f.Add("Ref "+strings.Repeat("9", 300)+" ok. Ref 1 ok.", "Ref 1 ok. Ref "+strings.Repeat("9", 300)+" ok.", false)
	f.Add("Section ４.２ 第4条 Раздел 4.2 ok", "Section 4.2 第5条 Раздел 2.4 ok", false)
	f.Add("Section 4.2 \xff requires \xc3", "Section 2.4 \xff requires \xc3\x28", true)
	f.Add("Section 4.2 requ", "Section 5.1 requires signoff.", true)
	f.Add("x", "Lead text. The fee is 10. The rate is 20.", true)
	f.Add(japaneseLead+"彼は行かないです。", japaneseLead+"彼は行きます。", false)
	f.Add(japaneseLead+"彼はいかないで帰る。", japaneseLead+"彼はいって帰る。", false)
	f.Add(koreanLead+"학교에 안 가.", koreanLead+"학교에 가.", false)
	f.Add(koreanLead+"상자 안 내용이다.", koreanLead+"상자 내부 내용이다.", false)
	f.Add(koreanLead+"글씨가 안 보입니다.", koreanLead+"글씨가 보입니다.", false)
	f.Add("Lead text. Row 4.2. Row 5.1. End of list.", "Lead text. Row 5.1. Row 4.2. End of list.", false)
	f.Add("Lead text.\nFee 10\nFee 20\nTax 30\nEnd", "Lead text.\nFee 20\nFee 10\nTax 30\nEnd", true)
	f.Add("Lead text. Fee 10; Fee 20; Tax 30; end", "Lead text. Fee 20; Fee 10; Tax 30; end", false)
	f.Add("Lead text. Opens on 2026-03-15 at noon.", "Lead text. Opens on 2026/03/15 at noon.", false)
	f.Add("Lead text. Store at -5 degrees.", "Lead text. Store at 5 degrees.", false)
	f.Add("3. The vendor shall deliver the goods. 4. The buyer shall pay within 30 days of delivery.", "4. The buyer shall pay within 30 days of delivery. The agent countersigns the receipt under clause 3 ok.", false)
	f.Add("Lead text here. Fee 77;Fee 96,Fee 31; Done.", "Lead text here. Fee 96;Fee 77,Fee 31; Done.", false)
	f.Add("fee: 18. tax: 45.", "fee: 45. tax: 18.", false)
	f.Add("Fee 10; 20; 30; Tax 40. End.", "Fee 10; 40; 30; Tax 20. End.", false)
	f.Fuzz(func(t *testing.T, a, b string, cut bool) {
		if len(a)+len(b) > 16<<10 {
			t.Skip()
		}
		require.False(t, meaningBearingDifference(a, a, cut))
		if !cut {
			require.Equal(t, meaningBearingDifference(a, b, false), meaningBearingDifference(b, a, false))
		}
		cand, exc := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
		want := hasMeaningBearingSignalDiff(&cand, &exc, cut)
		require.Equal(t, meaningBearingDifference(a, b, cut), want)
		require.Equal(t, want, hasMeaningBearingSignalDiff(&cand, &exc, cut))
		// A prefix cut at a sentence or line end never holds a replaced number.
		for i, seen := 0, 0; i < len(b) && seen < 32; i++ {
			if b[i] != '.' && b[i] != '\n' {
				continue
			}
			seen++
			prefix := extractMeaningSignals(b[:i+1], false)
			full := extractMeaningSignals(b, false)
			require.False(t, localNumberReplacement(&prefix, &full), "prefix %q", b[:i+1])
		}
	})
}

func BenchmarkDiverseSelectionNearDuplicates(b *testing.B) {
	const section = "The regional receiving team records each shipment on arrival and reviews the intake entry with the depot supervisor. The signed manifest lists %d containers for handling. "
	for _, withLines := range []bool{false, true} {
		in := make([]domain.ScoredChunk, 100)
		for i := range in {
			var body strings.Builder
			for j := range 12 {
				fmt.Fprintf(&body, section, 100+i*12+j)
			}
			id := fmt.Sprintf("doc-%d", i)
			in[i] = domain.ScoredChunk{
				Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(id), Text: body.String()},
				Score: .9,
			}
			if withLines {
				// Each section sits on its own source line.
				in[i].Chunk.Text, in[i].Chunk.SourceLineBoundaries = chunkWithLines(strings.ReplaceAll(strings.TrimSpace(body.String()), "handling. ", "handling.\n"))
			}
		}
		name := "without lines"
		if withLines {
			name = "with lines"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var lines []string
				if withLines {
					lines = buildLineViews(in)
				}
				if _, _, err := trimChunksForSynthesis(b.Context(), in, 2400, .55, config.SynthesisContextPolicyDiverse, lines); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
