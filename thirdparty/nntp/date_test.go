package nntp

import "testing"

// "-0800 (UTC)": the numeric offset counts, not the zone comment
func TestParseDateOffsetWithComment(t *testing.T) {
	for _, s := range []string{
		"Fri, 04 Dec 2026 13:53:30 -0800 (UTC)",
		"Fri, 04 Dec 2026 13:53:30 -0800",
	} {
		d, err := parseDate(s)
		if err != nil || d.UTC().Hour() != 21 {
			t.Errorf("%q: got %v, %v; want 21:53:30 UTC", s, d.UTC(), err)
		}
	}
}
