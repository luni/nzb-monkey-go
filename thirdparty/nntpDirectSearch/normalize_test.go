package nntpDirectSearch

import "testing"

func TestNormalizeHeader(t *testing.T) {
	m := newHeaderMatcher("Example Deutsche Hörbuch-Sammlung – 2023")
	for _, subj := range []string{
		`(001/154) - Description - "Example Deutsche Hrbuch-Sammlung  2023.par2" - 43,14 GB - yEnc (1/1)`, // as posted
		`"example deutsche hörbuch-sammlung – 2023.part01.rar" yEnc (1/99)`,                               // UTF-8
		"\"Example Deutsche H\xf6rbuch-Sammlung \x96 2023.rar\" yEnc (1/9)",                               // Latin-1 / cp1252
	} {
		if !m.match([]byte(subj)) {
			t.Errorf("no match: %q", subj)
		}
	}
	if m.match([]byte(`"Example Deutsche Hrbuch-Sammlung 2022.par2"`)) {
		t.Error("matched a different year")
	}
	if got := string(NormalizeHeader([]byte("  A\tB  –  C "), nil)); got != "a b c" {
		t.Errorf("NormalizeHeader: %q", got)
	}
}

func TestHeaderMatcherNonASCIIOnlyHeader(t *testing.T) {
	matcher := newHeaderMatcher("日本語")
	if !matcher.match([]byte(`[1/1] - "日本語-file.rar" yEnc (1/1)`)) {
		t.Fatal("exact non-ASCII subject did not match")
	}
	if matcher.match([]byte(`[1/1] - "noise.rar" yEnc (1/1)`)) {
		t.Fatal("non-ASCII-only header matched unrelated noise")
	}
}

func TestMatchFastSubjectEntityEscaped(t *testing.T) {
	matcher := newHeaderMatcher("A&B")
	if !matchFastSubject(matcher, []byte("A&amp;B-file.rar")) {
		t.Fatal("entity-escaped subject did not match")
	}
}
