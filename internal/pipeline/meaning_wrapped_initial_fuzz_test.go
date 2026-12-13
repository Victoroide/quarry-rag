package pipeline

import "testing"

func FuzzWrappedInitialOnlyRemovesIncidentalReadings(f *testing.F) {
	lines := wrappedInitialLines()
	for i := 0; i < len(lines); i += 97 {
		f.Add(lines[i])
	}
	for _, line := range []string{"S. 48 states", "p. 12", "pág. 3-5", "(s. 3)", "Page 3 of 48", "\xff", "p.\u0301 3"} {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line string) {
		if len(line) > 4<<10 {
			t.Skip()
		}
		assertWrappedInitialOnlyRemovesIncidentalReadings(t, line)
	})
}
