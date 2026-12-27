package app

import "testing"

// A typed amount is taken exactly as written or refused; it is never guessed.
func TestParsePointsNeverGuessesAnAmount(t *testing.T) {
	for raw, want := range map[string]int64{"1": 1, " 250 ": 250, "1,000": 1000, "1,250,000": 1250000} {
		if got, err := parsePoints(raw); err != nil || got != want {
			t.Errorf("parsePoints(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "0", "-5", "10.5", "10,5", "1e3", "abc", "5 points", "99999999999999999999"} {
		if got, err := parsePoints(raw); err == nil {
			t.Errorf("parsePoints(%q) = %d, want a refusal", raw, got)
		}
	}
}
