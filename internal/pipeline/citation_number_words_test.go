package pipeline

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnmatchedNumbersReadNumberWords(t *testing.T) {
	for _, tc := range []struct{ excerpt, sentence, want string }{
		{"The warranty lasts seven years", "The warranty lasts 7 years", ""},
		{"The warranty lasts seven years", "The warranty lasts 8 years", "8"},
		{"El plazo es de quince días", "The term is 15 days", ""},
		{"El plazo es de quince días", "The term is 16 days", "16"},
		{"A seven-year term", "A 7-year term", ""},
		// The parts of a compound are not numbers of the text.
		{"Seven hundred seats", "There are 700 seats, not 7, 100 or 107", "7|100|107"},
		{"Twenty-five seats", "There are 25 seats, not 20 or 5", "20|5"},
		{"Twenty five seats", "There are 25 seats, not 20 or 5", "20|5"},
		{"TWENTY‑FIVE SEATS", "There are 25 seats, not 20 or 5", "20|5"},
		{"One hundred and forty-two seats", "There are 142 seats, not 100, 42 or 2", "100|42|2"},
		{"Two hundred\nand three thousand and four", "It is 203,004, not 200, 203 or 3,000", "200|203|3,000"},
		{"One Thousand, Two Hundred Fifty dollars", "It is 1,250, not 1,000 or 250", "1,000|250"},
		{"Nineteen hundred seats", "There are 1,900 seats, not 19", "19"},
		{"Two million three hundred thousand", "It is 2,300,000, not 2 or 300,000", "2|300,000"},
		{"Son treinta y cinco días", "It is 35 days, not 30 or 5", "30|5"},
		{"Son veintiún días y veintidós noches", "It is 21 days and 22 nights, not 20", "20"},
		{"SON VEINTISEIS DIAS Y DIECISÉIS NOCHES", "It is 26 days and 16 nights", ""},
		{"Son veintidós días", "It is 22 days", ""},
		{"Son veintido\u0301s días", "It is 22 days, not 20", "20"},
		{"Twenty-\nfive seats", "There are 25 seats, not 20 or 5", "20|5"},
		{"Paga un mil quinientos euros", "It is 1,500 euros, not 1,000 or 500", "1,000|500"},
		{"Son ciento una páginas", "It has 101 pages, not 100 or 1", "100|1"},
		{"Son quinientas treinta y una mil personas", "It is 531,000 people, not 531 or 1,000", "531|1,000"},
		{"Son dos mil quinientos millones", "It is 2,500,000,000, not 2,500", "2,500"},
		{"La deuda es de mil millones", "It is 1,000,000,000, not 1,000 or 1,000,000", "1,000|1,000,000"},
		// Neighbors that do not form one number.
		{"Between twenty and thirty days", "Between 20 and 30 days, not 50", "50"},
		{"Between one hundred and two hundred days", "Between 100 and 200 days, not 102", "102"},
		{"Between one hundred and ninety and two hundred days", "Between 190 and 200 days, not 100 or 90", "100|90"},
		{"Between one hundred and ninety days", "It is 190, not 100 or 90", "100|90"}, // the words have both meanings
		{"From one thousand and two thousand days", "From 1,000 and 2,000 days, not 1,002", "1,002"},
		{"Between two million and three million", "It is 2,000,000 or 3,000,000, not 5,000,000", "5,000,000"},
		{"Between two million and three thousand million", "Not 3,002,000,000 or 2,003,000", "3,002,000,000|2,003,000"},
		{"Between two thousand and nineteen hundred", "It is 2,000 or 1,900, not 3,900", "3,900"},
		{"Entre mil y cinco personas de los grupos", "It is 1,000 and 5, not 1,005", "1,005"},
		{"A thousand a year", "It is 1,000, not 1,001", "1,001"},
		{"A thousand, two or three", "It is 1,000, 2 or 3, not 1,002", "1,002"},
		{"Entre treinta y cuarenta días", "Between 30 and 40 days, not 70", "70"},
		{"Twenty - five", "It is 20 and 5, not 25", "25"},
		{"Twenty\n\nFive", "It is 20 and 5, not 25", "25"},
		{"The film is two mil thick", "It is 2, not 2000", "2000"},
		// One is mostly an article or a pronoun.
		{"One of the rooms has a door", "It has 1 room", "1"},
		{"Es una de las salas, un aula o uno", "It has 1 room", "1"},
		{"A hundred rooms and one thousand beds", "It has 100 rooms and 1,000 beds, not 1", "1"},
		{"Un millón de euros", "It is 1,000,000 euros, not 1", "1"},
		{"Zero defects", "It has 0 defects", ""},
		{"Cero errores", "It has 0 defects", ""},
		// Ordinals, fractions and collective words.
		{"On the third floor, en el tercero", "On floor 3", "3"},
		{"The twenty-first century", "Not 20, 21 or 1", "20|21|1"},
		{"The one hundred and fifth", "Not 100 or 105", "100|105"},
		{"A ten-second and a five second delay and more", "It waits 10 and 5 seconds", ""},
		{"Dura veinte segundos", "It lasts 20 seconds", ""},
		{"Two thirds or three-quarters", "Not 2 or 3", "2|3"},
		{"Dos tercios del total y las tres cuartas partes", "Not 2 or 3", "2|3"},
		{"Two dozen eggs, dos docenas, a dozen", "Not 2, 24 or 12", "2|24|12"},
		{"A couple of days, un par de días", "It takes 2 days", "2"},
		{"Half a million, medio millón", "Not 1,000,000 or 500,000", "1,000,000|500,000"},
		{"Several hundred and fifty thousand people, millions", "Not 100, 50, 150,000 or 1,000,000", "100|50|150,000|1,000,000"},
		{"Two and a half years", "It lasts 2.5 years, not 2", "2"},
		{"Son tres y medio, dos millones y medio", "It is 3.5, not 3 or 2,000,000", "3|2,000,000"},
		{"Two and a quarter years", "Not 2", "2"},
		// Decimals.
		{"Four point five percent", "It is 4.5%, not 4 or 5", "4|5"},
		{"One point zero five", "It is 1.05, not 1.5", "1.5"},
		{"Zero point two five", "It is 0.25, not 0.2", "0.2"},
		{"El cuatro coma cinco por ciento", "It is 4.5%, not 4, 5 or 100", "4|5|100"},
		{"El tres coma ciento veinticinco", "It is 3.125, not 3 or 125", "3|125"},
		{"Four point five million", "It is 4,500,000, not 4.5", "4.5"},
		{"At this point five people came", "There are 5 people", ""},
		{"Two point five twenty times", "It is 2.5 and 20, not 2.52", "2.52"},
		{"Two point fifteen five times", "It is 2.15 and 5, not 2.155", "2.155"},
		{"Two million and a half", "Not 2000000.5", "2000000.5"},
		// Percentages in words.
		{"El dos por mil y el diez por cien de la suma", "Not 1,000 or 100", "1,000|100"},
		{"El sesenta por\n\nLa ley ciento (60%)", "Not 100", "100"},
		{"Se vende por un mil euros de los fondos", "It costs 1,000", ""},
		{"Costó ciento veinte euros por mil doscientas piezas", "It is 120 for 1,200", ""},
		// Years.
		{"Since nineteen ninety-nine", "Since 1999, not 19 or 99", "19|99"},
		{"In twenty twenty-four", "In 2024, not 20 or 24", "20|24"},
		{"In twenty twenty-four the hall opened", "In 2024, not 20 or 24", "20|24"},
		{"Fifteen-twenty days", "It takes 15 or 20 days, not 1520", "1520"},
		{"Rooms twelve twenty and thirty", "Rooms 12, 20 and 30, not 1220", "1220"},
		{"Room nineteen five times", "Room 19, 5 times, not 1905", "1905"},
		{"The fifteen twenty thousand dollar loans", "It has 15 loans of 20,000, not 1520", "1520"},
		{"Salas dieciocho veinte", "Rooms 18 and 20, not 1820", "1820"},
		{"Desde el dos de mayo de mil novecientos noventa y nueve, según las actas", "Since 1999-05-02", ""},
		{"Sixteen seventeen-year-olds", "It is 16, not 1617", "1617"},
		// Digits with a word.
		{"It costs 2 million", "It costs 2,000,000", ""},
		{"It costs 2,000,000", "It costs 2 million", ""},
		{"It costs two million", "It costs 2 million", ""},
		{"It costs two million", "It costs 3 million", "3"},
		{"It costs 2.5 million", "It costs 2,500,000, not 2,000,000", "2,000,000"},
		{"Cuesta 3 mil euros", "It costs 3,000, not 1,000", "1,000"},
		{"El coste de los equipos es de 3 mil euros", "It costs 3,000, not 1,000", "1,000"},
		{"It costs two thousand 500 dollars", "It does not cost 2000", "2000"},
		{"Group 2 (3 million)", "Not 2,000,000", "2,000,000"},
		{"See 1.2.3 thousand", "Not 12.3", "12.3"},
		{"Cuesta 3 mil 500 euros", "It does not cost 3000 or 1000", "3000|1000"},
		{"Cuesta 3 mil quinientos euros", "It does not cost 3000 or 500", "3000|500"},
		{"Cuesta 3 mil millones", "It costs 3,000,000,000, not 3000", "3000"},
		{"Cuesta 3 millones y medio", "It does not cost 3,000,000", "3,000,000"},
		{"Cuesta dos mil 500 euros", "It does not cost 2,000", "2,000"},
		{"Son VEINTICINCO MIL 00/100 BOLIVIANOS", "It is 25,000, not 25 or 1,000", "25|1,000"},
		// Words that another language also has.
		{"Take the tablet once a day and run it with MS-DOS", "Not 11 or 2", "11|2"},
		{"The tablet from Las Vegas is for use once a day", "Not 11", "11"},
		{"Il y a un mal de dos", "Not 2", "2"},
		{"Son las once y dos de los turnos", "It is 11 and 2", ""},
		{"A capital dos estados tem doce de leite", "Not 2 or 12", "2|12"},
		{"Ten dokument jest nowy", "Not 10", "10"},
		{"The term is ten days", "It is 10 days", ""},
		{"Tiene quince años", "He is 15", ""},
		{"Aforo: quince mil personas", "It holds 15,000, not 15 or 1,000", "15|1,000"},
		{"A maioria dos alunos nasceu em Los Angeles", "Not 2", "2"},
		{"Mal au dos et douleur du genou, El Paso", "Not 2", "2"},
		// Only the excerpt is read.
		{"The term is 7 days", "The term is eight days", ""},
	} {
		t.Run(tc.excerpt+"/"+tc.sentence, func(t *testing.T) {
			_, citations := VerifyCitations(tc.sentence+" [1].", numberExcerpts(tc.excerpt))
			require.Len(t, citations, 1)
			require.Equal(t, tc.want, strings.Join(citations[0].UnmatchedNumbers, "|"))
		})
	}
}

func spellEnglish(n int, and string) string {
	small := strings.Fields("zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen")
	tens := strings.Fields("- - twenty thirty forty fifty sixty seventy eighty ninety")
	for _, scale := range []struct {
		value int
		name  string
	}{{1_000_000, " million"}, {1_000, " thousand"}, {100, " hundred"}} {
		if n >= scale.value {
			words := spellEnglish(n/scale.value, and) + scale.name
			switch rest := n % scale.value; {
			case rest == 0:
				return words
			case rest < 100:
				return words + and + spellEnglish(rest, and)
			default:
				return words + " " + spellEnglish(rest, and)
			}
		}
	}
	switch {
	case n < 20:
		return small[n]
	case n%10 == 0:
		return tens[n/10]
	}
	return tens[n/10] + "-" + small[n%10]
}

// spellSpanish writes n before a noun, so one is un or una.
func spellSpanish(n int, feminine bool) string {
	small := strings.Fields("cero un dos tres cuatro cinco seis siete ocho nueve diez once doce trece catorce quince dieciséis diecisiete dieciocho diecinueve veinte veintiún veintidós veintitrés veinticuatro veinticinco veintiséis veintisiete veintiocho veintinueve")
	tens := strings.Fields("- - - treinta cuarenta cincuenta sesenta setenta ochenta noventa")
	hundreds := strings.Fields("- ciento doscientos trescientos cuatrocientos quinientos seiscientos setecientos ochocientos novecientos")
	if feminine {
		small[1], small[21] = "una", "veintiuna"
		for i := 2; i < len(hundreds); i++ {
			hundreds[i] = strings.TrimSuffix(hundreds[i], "os") + "as"
		}
	}
	join := func(words string, rest int) string {
		if rest == 0 {
			return words
		}
		return words + " " + spellSpanish(rest, feminine)
	}
	switch {
	case n >= 2_000_000:
		return join(spellSpanish(n/1_000_000, false)+" millones", n%1_000_000)
	case n >= 1_000_000:
		return join("un millón", n%1_000_000)
	case n >= 2_000:
		return join(spellSpanish(n/1_000, feminine)+" mil", n%1_000)
	case n >= 1_000:
		return join("mil", n%1_000)
	case n == 100:
		return "cien"
	case n > 100:
		return join(hundreds[n/100], n%100)
	case n < 30:
		return small[n]
	case n%10 == 0:
		return tens[n/10]
	}
	return tens[n/10] + " y " + small[n%10]
}

var plainSpanish = strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u")

// TestNumberTablesAreReadOnce compares a table with one of four times the length. The
// time grows about sixteen times if each number searches the rest of the table for a
// word, and about four times if it does not.
func TestNumberTablesAreReadOnce(t *testing.T) {
	fastest := func(numbers int) time.Duration {
		excerpts := numberExcerpts(strings.Repeat("1 ", numbers))
		best := time.Duration(math.MaxInt64)
		for range 5 {
			start := time.Now()
			_, citations := VerifyCitations("It has 98 parts [1].", excerpts)
			best = min(best, time.Since(start))
			require.Equal(t, []string{"98"}, citations[0].UnmatchedNumbers)
		}
		return best
	}
	short, long := fastest(1<<13), fastest(1<<15)
	require.Less(t, long, 9*short, "%v for the short table", short)
}

// TestNumberWordsHaveOneValue spells numbers in the usual ways; each excerpt
// contains that number and no other.
func TestNumberWordsHaveOneValue(t *testing.T) {
	numbers := []int{999_999, 1_000_000, 1_000_001, 2_000_000, 21_000_000, 999_999_999}
	for n := 2; n < 2_200; n++ {
		numbers = append(numbers, n)
	}
	for n := 2_201; n < 1_000_000; n += 397 {
		numbers = append(numbers, n)
	}
	for _, n := range numbers {
		english, spanish := spellEnglish(n, " and "), spellSpanish(n, false)
		for _, text := range []string{
			"the " + english + " days", "the " + spellEnglish(n, " ") + " days", "THE " + strings.ToUpper(strings.ReplaceAll(english, "-", " ")) + " DAYS",
			"los " + spanish + " días", "las " + spellSpanish(n, true) + " horas", "LOS " + strings.ToUpper(spanish) + " DÍAS", "los " + plainSpanish.Replace(spanish) + " dias",
		} {
			require.Equal(t, []string{strconv.Itoa(n)}, slices.Collect(maps.Keys(newExcerptNumbers(text).values)), text)
		}
	}
}

// TestChangedNumbersOfWordsStayListed answers sentences that have number words
// with digits, and then with each other last digit.
func TestChangedNumbersOfWordsStayListed(t *testing.T) {
	type pair struct{ excerpt, answer string }
	var pairs []pair
	phrases := numberPhraseDigits()
	for _, text := range questionSetTexts(t) {
		for sentence := range strings.SplitSeq(strings.NewReplacer(". ", ".\n", "。", "。\n").Replace(text), "\n") {
			digits := numberPhrase.ReplaceAllStringFunc(sentence, func(phrase string) string {
				if digits, ok := phrases[strings.ReplaceAll(strings.ToLower(phrase), "-", " ")]; ok {
					return digits
				}
				require.Contains(t, []string{"one", "zero", "point"}, strings.ToLower(phrase))
				return phrase
			})
			if digits != sentence {
				pairs = append(pairs, pair{text, strings.TrimSpace(digits)})
			}
		}
	}
	sets := len(pairs)
	english := []string{
		"The tenant pays %s dollars within %s days of the notice.", "Records are kept for %s months and reviewed every %s weeks.",
		"The hall seats %s people and has %s exits.", "At least %s of the %s members must be present.",
		"The device stores %s readings and sends them each %s minutes.", "From %s to %s units are shipped from the plant.",
	}
	spanish := []string{
		"El inquilino paga %s dólares en un plazo de %s días.", "Los registros se guardan %s meses y se revisan cada %s semanas.",
		"La sala tiene %s asientos y las salidas son %s.", "Al menos %s de los %s socios deben asistir.",
		"El equipo guarda %s lecturas y las envía cada %s minutos.", "De %s a %s unidades salen del almacén.",
	}
	numbers := []int{2, 3, 5, 7, 11, 12, 14, 15, 18, 21, 24, 30, 36, 45, 60, 72, 90, 100, 120, 150, 180, 250, 365, 400, 500, 750, 1_000, 1_250, 2_000, 5_000, 12_500, 45_000, 100_000, 250_000, 999_999, 1_500_000}
	for i, a := range numbers {
		b := numbers[(i*7+5)%len(numbers)]
		for j := range english {
			pairs = append(pairs,
				pair{fmt.Sprintf(english[j], spellEnglish(a, " and "), spellEnglish(b, " and ")), fmt.Sprintf(english[j], strconv.Itoa(a), strconv.Itoa(b))},
				pair{fmt.Sprintf(spanish[j], spellSpanish(a, false), spellSpanish(b, false)), fmt.Sprintf(spanish[j], strconv.Itoa(a), strconv.Itoa(b))})
		}
	}
	listed := func(p pair, answer string) bool {
		_, citations := VerifyCitations(strings.TrimRight(answer, ".。")+" [1].", numberExcerpts(p.excerpt))
		require.Len(t, citations, 1, answer)
		return citations[0].UnmatchedNumbers != nil
	}
	for _, group := range []struct {
		name  string
		pairs []pair
	}{{"question sets", pairs[:sets]}, {"composed sentences", pairs[sets:]}} {
		alarms, wrong, found := 0, 0, 0
		for _, p := range group.pairs {
			if listed(p, p.answer) {
				alarms++
				t.Logf("listed: %q", p.answer)
			}
			for _, answer := range changeDigits(p.answer) {
				wrong++
				if listed(p, answer) {
					found++
				} else if testing.Verbose() {
					t.Logf("missed: %q for %q", answer, p.excerpt)
				}
			}
		}
		t.Logf("%s: right answers with the field: %d of %d; with a changed digit: %d of %d", group.name, alarms, len(group.pairs), found, wrong)
		require.Zero(t, alarms, group.name)
		require.Greater(t, float64(found)/float64(wrong), .96, group.name)
	}
}

// numberPhrase matches number words that stand next to each other.
var numberPhrase = func() *regexp.Regexp {
	words := "one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|(?:thir|four|fif|six|seven|eigh|nine)teen|twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|hundred|thousand|zero|point"
	return regexp.MustCompile(`(?i)\b(?:` + words + `)(?:(?: and |[ -])(?:` + words + `))*\b`)
}()

// numberPhraseDigits gives the digits of each phrase of the question sets.
func numberPhraseDigits() map[string]string {
	digits := map[string]string{"zero point nine two": "0.92", "sixteen hundred": "1600", "two and eight": "2 and 8", "three and four": "3 and 4"}
	for n := 2; n < 100_000; n++ {
		value := strconv.Itoa(n)
		digits[strings.ReplaceAll(spellEnglish(n, " "), "-", " ")] = value
		digits[strings.ReplaceAll(spellEnglish(n, " and "), "-", " ")] = value
	}
	return digits
}
