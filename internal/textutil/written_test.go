package textutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWrittenValues(t *testing.T) {
	number := func(text, plain string) Written { return Written{Text: text, Plain: plain} }
	grouped := func(text, plain string) Written { return Written{Text: text, Plain: plain, Grouped: true} }
	day := func(text, plain string) Written { return Written{Text: text, Plain: plain, Day: true} }
	for text, want := range map[string][]Written{
		"1,234 and 1.234":           {grouped("1,234", "1234"), grouped("1.234", "1234")},
		"1,234,567.50 EUR":          {grouped("1,234,567.50", "1234567.5")},
		"1.234.567,00 €":            {grouped("1.234.567,00", "1234567")},
		"1 234 567,5; 1\u00a0234":   {grouped("1 234 567,5", "1234567.5"), grouped("1\u00a0234", "1234")},
		"1’234’567.25 and 1'234":    {grouped("1’234’567.25", "1234567.25"), grouped("1'234", "1234")},
		"(-1,234)":                  {grouped("1,234", "1234")},
		"1,000-2,000":               {grouped("1,000", "1000"), grouped("2,000", "2000")},
		"金額は123,456円":               {grouped("123,456", "123456")},
		"16.50, 16,5 and 1.0":       {number("16.50", "16.5"), number("16,5", "16.5"), number("1.0", "1")},
		"100 in 2023, 007":          {number("100", "100"), number("2023", "2023"), number("007", "007")},
		"in 2023 100 units":         {number("2023", "2023"), number("100", "100")},
		"0,123 and 1.10":            {number("0,123", "0.123"), number("1.10", "1.1")},
		"1,23 costs 1234,5":         {number("1,23", "1.23"), number("1234,5", "1234.5")},
		"1.2.3 1,234,56 12,34,567":  nil,
		"1,234.567.8 1234,567,890":  nil,
		"B1,234 3f2 1,234kg v1.234": nil,
		"2024-03-01, 2024/3/1":      {day("2024-03-01", "2024-03-01"), day("2024/3/1", "2024-03-01")},
		"01.03.2024 and 1.3.2024.":  {day("01.03.2024", "2024-03-01"), day("1.3.2024", "2024-03-01")},
		"31/12/2024 12/31/2024":     {day("31/12/2024", "2024-12-31"), day("12/31/2024", "2024-12-31")},
		"05-05-2024":                {day("05-05-2024", "2024-05-05")},
		"March 1, 2024":             {day("March 1, 2024", "2024-03-01")},
		"Mar. 1st 2024":             {day("Mar. 1st 2024", "2024-03-01")},
		"the 1st of March 2024":     {day("1st of March 2024", "2024-03-01")},
		"el 1 de marzo de 2024":     {day("1 de marzo de 2024", "2024-03-01")},
		"1 March, 2024":             {day("1 March, 2024", "2024-03-01")},
		"31.02.2024, 12.31.2024":    nil,
	} {
		assert.Equal(t, want, WrittenValues(text), text)
	}
	for _, text := range []string{"01/03/2024", "01-03-2024", "01/03/24", "01.03.24", "2024-13-01", "March 32, 2024", "1. März 2024", "March 2024", "2024-03-01-5", "2024-03-01T10"} {
		for _, value := range WrittenValues(text) {
			assert.False(t, value.Day, "%s as %s", text, value.Plain)
		}
	}
}

func FuzzWrittenValues(f *testing.F) {
	for _, text := range []string{"1,234,567.50 on March 1, 2024", "01.03.2024 1’234 1\u00a0234,5", "\xff1,234\xff", "1 234 5678 9"} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		for _, value := range WrittenValues(text) {
			again := WrittenValues(value.Plain)
			if len(again) == 1 && again[0].Grouped {
				continue // 123.4560 is 123.456, which could also be 123456.
			}
			if len(again) != 1 || again[0].Plain != value.Plain || again[0].Day != value.Day {
				t.Fatalf("%q is %q, which reads as %v", value.Text, value.Plain, again)
			}
		}
	})
}
