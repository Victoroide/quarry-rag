package extractor

import "testing"

func TestNumberFormatText(t *testing.T) {
	for _, tt := range []struct {
		code     string
		number   float64
		from1904 bool
		want     string
	}{
		{"General", 0.1 + 0.2, false, "0.3"},
		{"General", -0.5, false, "-0.5"},
		{"General", 123456789012345680, false, "123456789012346000"},
		{"General", 1e21, false, "1E+21"},
		{"General", 1.5e-10, false, "1.5E-10"},
		{"General", 0.00001234, false, "0.00001234"},
		{"#,##0.00", 16.4956, false, "16.4956"},
		{`"£"#,##0;[Red]\-"£"#,##0`, 1200, false, "1200"},
		{`#,##0.0" days"`, 3, false, "3"}, // Letters in quotes are no date.
		{`#,##0\d`, 3, false, "3"},
		{"0.0%", 0.07, false, "7%"},
		{`\+0.0%;\-0.0%;0.0%`, -0.123, false, "-12.3%"},
		{"00000", 420, false, "00420"},
		{"00000", 1.5, false, "1.5"},
		{"0", 7, false, "7"},
		{"dd/mm/yyyy", 45352, false, "2024-03-01"},
		{"dd/mm/yyyy", 45352, true, "2028-03-02"},
		{"dd/mm/yyyy", 45352.5, false, "2024-03-01 12:00:00"},
		{"mmm yyyy", 45352, false, "2024-03-01"},
		{"[$-407]d. mmmm yyyy;@", 45352, false, "2024-03-01"},
		{"yyyy-mm-dd hh:mm", 45352, false, "2024-03-01 00:00:00"},
		{"yyyy-mm-dd", 1, false, "1900-01-01"},
		{"yyyy-mm-dd", 59, false, "1900-02-28"},
		{"yyyy-mm-dd", 60, false, "1900-02-29"},
		{"yyyy-mm-dd", 61, false, "1900-03-01"},
		{"yyyy-mm-dd", 0, true, "1904-01-01"},
		{"yyyy-mm-dd", 0, false, "0"},
		{"yyyy-mm-dd", -1, false, "-1"},
		{"yyyy-mm-dd", 2958465, false, "9999-12-31"},
		{"yyyy-mm-dd", 2958466, false, "2958466"},
		{"yyyy-mm-dd", 1e300, false, "1E+300"},
		{"h:mm AM/PM", 0.75, false, "18:00:00"},
		{"mm:ss", 0.5, true, "12:00:00"},
		{"[h]:mm:ss", 1.25, false, "30:00:00"},
		{"[mm]:ss", -0.5, false, "-12:00:00"},
		{"yyyy-mm-dd hh:mm:ss", 45352.999999999, false, "2024-03-02 00:00:00"},
		{`[=0]"";yyyy\-mm\-dd`, 45352, false, "2024-03-01"},
		{`[=0]"-";0.0%`, 0.5, false, "50%"},
		{"0;yyyy", 5, false, "5"}, // The second section is that of negative numbers.
		{"mm:ss.0", 83.4 / daySeconds, false, "00:01:23.4"},
		{"[h]:mm:ss.00", 83.45 / daySeconds, false, "0:01:23.45"},
		{"yyyy-mm-dd hh:mm:ss.000", 45352.5, false, "2024-03-01 12:00:00.000"},
		{"[ss].0", 83.4 / daySeconds, false, "0:01:23.4"},
		{"ss.0000", 0.4 / daySeconds, false, "00:00:00.400"}, // At most 3 digits.
		{"[h]:mm:ss.0", -0.4 / daySeconds, false, "-0:00:00.4"},
		{"[h]:mm", 1e300, false, "1E+300"},
		{"0_d", 3, false, "3"}, // The letter only sets the width of a space.
		{"[Red", 5, false, "5"},
		{`"open`, 5, false, "5"},
	} {
		if got := parseNumberFormat(tt.code).text(tt.number, tt.from1904); got != tt.want {
			t.Errorf("%q with %v (1904: %t) = %q, want %q", tt.code, tt.number, tt.from1904, got, tt.want)
		}
	}
}
