package chunker

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

const (
	zhProse = "量子计算机利用量子比特的叠加和纠缠来执行计算。与传统计算机不同，量子比特可以同时处于多个状态，这使得某些问题的求解速度大大提高。研究人员正在努力降低错误率并扩展系统规模。"
	jaProse = "東京都は日本の首都であり、政治や経済の中心地です。多くの企業の本社が集まっており、世界有数の大都市として知られています。"
	thProse = "ประเทศไทยเป็นประเทศในเอเชียตะวันออกเฉียงใต้ที่มีประวัติศาสตร์ยาวนานและวัฒนธรรมที่หลากหลายซึ่งดึงดูดนักท่องเที่ยวจากทั่วโลก"
)

type classifyCase struct {
	name     string
	text     string
	wantKind ChunkKind
	wantQual ChunkQuality
}

func runClassifyCases(t *testing.T, cases []classifyCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, quality := Classify(tc.text)
			if kind != tc.wantKind || quality != tc.wantQual {
				t.Fatalf("Classify(%q) = %s/%s, want %s/%s", tc.text, kind, quality, tc.wantKind, tc.wantQual)
			}
		})
	}
}

func TestClassifyUnspacedProse(t *testing.T) {
	runClassifyCases(t, []classifyCase{
		{"chinese", zhProse, KindBody, QualityHigh},
		{"chinese repeated", strings.Repeat(zhProse, 4), KindBody, QualityHigh},
		{"chinese sentence", "我们的服务在发生故障后会自动重启工作进程。", KindBody, QualityHigh},
		{"japanese", jaProse, KindBody, QualityHigh},
		{"japanese sentence", "サービスは障害の後にワーカーを自動的に再起動します。", KindBody, QualityHigh},
		{"thai", thProse, KindBody, QualityHigh},
		{"thai sentence", "บริการจะเริ่มการทำงานใหม่โดยอัตโนมัติหลังจากเกิดข้อผิดพลาด", KindBody, QualityHigh},
		{"lao", "ລາວເປັນປະເທດທີ່ບໍ່ມີທາງອອກສູ່ທະເລໃນອາຊີຕາເວັນອອກສ່ຽງໃຕ້", KindBody, QualityHigh},
		{"khmer", "កម្ពុជាជាប្រទេសមួយនៅអាស៊ីអាគ្នេយ៍ដែលមានប្រវត្តិសាស្ត្រយូរលង់", KindBody, QualityHigh},
		{"myanmar with spaces", "မြန်မာနိုင်ငံသည် အရှေ့တောင်အာရှတွင် တည်ရှိသော နိုင်ငံတစ်ခုဖြစ်သည်။", KindBody, QualityHigh},
		{"tibetan", "བོད་ནི་ཨེ་ཤི་ཡའི་དབུས་སུ་ཡོད་པའི་ས་མཐོ་ཤོས་ཀྱི་ཡུལ་ཞིག་ཡིན།", KindBody, QualityHigh},
		{"english", "Quantum computers use the superposition and entanglement of qubits to perform calculations that classical machines cannot.", KindBody, QualityHigh},
	})
}

func TestClassifyRunningTextBoundaryForEveryScript(t *testing.T) {
	scripts := []struct {
		name string
		r    rune
	}{
		{"han", '字'},
		{"hiragana", 'あ'},
		{"katakana", 'ア'},
		{"thai", 'ก'},
		{"lao", 'ກ'},
		{"khmer", 'ក'},
		{"myanmar", 'က'},
		{"tibetan", 'ཀ'},
	}
	for _, script := range scripts {
		t.Run(script.name, func(t *testing.T) {
			below := strings.Repeat(string(script.r), runningTextRunes-1)
			at := strings.Repeat(string(script.r), runningTextRunes)
			if kind, quality := Classify(below); kind != KindBody || quality != QualityLow {
				t.Fatalf("%d characters: got %s/%s, want body/low", runningTextRunes-1, kind, quality)
			}
			if kind, quality := Classify(at); kind != KindBody || quality != QualityHigh {
				t.Fatalf("%d characters: got %s/%s, want body/high", runningTextRunes, kind, quality)
			}
		})
	}
}

func TestClassifyShortUnspacedTextStaysLow(t *testing.T) {
	runClassifyCases(t, []classifyCase{
		{"chinese labels", "工作经历 教育背景 专业技能", KindBody, QualityLow},
		{"chinese label lines", "个人信息\n联系方式\n自我评价", KindBody, QualityLow},
		{"japanese labels", "職務経歴 学歴 資格 自己PR", KindBody, QualityLow},
		{"thai labels", "ประสบการณ์ทำงาน การศึกษา ทักษะ", KindBody, QualityLow},
		{"thai labels of 15 characters", "ข้อมูลส่วนตัว ประวัติการทำงาน ความสามารถพิเศษ", KindBody, QualityLow},
		{"chinese contact line", "联系人：张伟 电话：13800138000 邮箱：zhangwei@example.com", KindBody, QualityLow},
		{"chinese chapter heading", "第三章 系统架构", KindBody, QualityLow},
		{"chinese title", "量子计算机的原理与应用", KindBody, QualityLow},
		{"katakana term", "コンピューターサイエンス", KindBody, QualityLow},
		{"fragment", "目录", KindBody, QualityLow},
		{"two fields that add up to the limit", strings.Repeat("字", 8) + " " + strings.Repeat("字", 8), KindBody, QualityLow},
		{"punctuation does not count", strings.Repeat("字", 10) + strings.Repeat("，", 10), KindBody, QualityLow},
		{"latin letters do not count", strings.Repeat("字", 10) + strings.Repeat("a", 10), KindBody, QualityLow},
		{"fifteen characters", strings.Repeat("字", 15), KindBody, QualityLow},
		{"sixteen characters", strings.Repeat("字", 16), KindBody, QualityHigh},
	})
}

func TestClassifyContactAndHeadersUnchanged(t *testing.T) {
	runClassifyCases(t, []classifyCase{
		{"chinese contact block", "电话 +86 138 0013 8000 邮箱 zhang@example.com 网址 www.example.com", KindContact, QualityLow},
		{"japanese contact block", "電話：03-1234-5678 メール：info@example.co.jp", KindContact, QualityLow},
		{
			"contact wins over running text",
			strings.Repeat("字", 16) + " a.b.c@example.com d.e.f@example.org g.h.i@example.net j.k.l@example.io",
			KindContact, QualityLow,
		},
		{"upper-case heading", "NORMAS DEL ARCHIVO RETENCIÓN ALMACENAMIENTO", KindHeader, QualityLow},
		{"empty", "  \n ", KindBody, QualityLow},
	})
}

func TestClassifySpacedScriptsUnchanged(t *testing.T) {
	runClassifyCases(t, []classifyCase{
		{"korean prose of six words", "서울은 대한민국의 수도이며 정치와 경제의 중심지입니다.", KindBody, QualityHigh},
		{"korean labels", "경력 학력 기술", KindBody, QualityLow},
		{"korean compound over sixteen syllables", "대한민국의수도이며정치와경제의중심지로서많은기업의본사", KindBody, QualityLow},
		{"english fragment of five words", "Comprehensive internationalization documentation requirements specification", KindBody, QualityLow},
		{"english fragment of three words", "See attached report.", KindBody, QualityLow},
		{"cyrillic fragment", "Москва столица России", KindBody, QualityLow},
		{"arabic fragment", "القاهرة عاصمة مصر", KindBody, QualityLow},
		{"long latin word", strings.Repeat("a", 40), KindBody, QualityLow},
		{
			"spanish prose",
			"El archivo conserva documentos durante cinco años y publica índices mediante servicios REST en Python y Redis, con almacenamiento en AWS S3.",
			KindBody, QualityHigh,
		},
	})
}

func TestHoldsRunningText(t *testing.T) {
	if holdsRunningText(nil) {
		t.Fatal("no fields hold running text")
	}
	if holdsRunningText([]string{"", ""}) {
		t.Fatal("empty fields hold running text")
	}
	if !holdsRunningText([]string{"字", strings.Repeat("字", runningTextRunes), "字"}) {
		t.Fatal("a later field of running text was missed")
	}
}

func TestUnspacedScriptsMatchDenseEstimate(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		var estimate tokenEstimate
		estimate.addRune(r)
		want := estimate.dense == 1 && !unicode.Is(unicode.Hangul, r)
		if got := unicode.In(r, unspacedScripts...); got != want {
			t.Fatalf("U+%04X: in unspacedScripts = %t, dense and not Hangul = %t", r, got, want)
		}
	}
}

func TestChunkerLabelsUnspacedChunksHigh(t *testing.T) {
	chunks := NewChunker(512, 64).Chunk("doc", strings.Repeat(zhProse, 4))
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d, want 1", len(chunks))
	}
	if got := chunks[0].Metadata["kind"]; got != string(KindBody) {
		t.Fatalf("kind = %v, want %s", got, KindBody)
	}
	if got := chunks[0].Metadata["quality"]; got != string(QualityHigh) {
		t.Fatalf("quality = %v, want %s", got, QualityHigh)
	}
}
