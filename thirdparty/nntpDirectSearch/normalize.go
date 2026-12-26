package nntpDirectSearch

import "bytes"

// NormalizeHeader makes header and subject comparable: ASCII lower case, non-ASCII bytes
// dropped, runs of whitespace collapsed to one space, trimmed. Posting tools often drop
// umlauts and typographic characters: "Hörbuch-Sammlung – 2023" is posted as
// "Hrbuch-Sammlung  2023"; both normalise to "hrbuch-sammlung 2023". dst is reused.
func NormalizeHeader(src, dst []byte) []byte {
	dst = dst[:0]
	space := false
	for _, c := range src {
		if c >= 0x80 {
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			space = true
			continue
		}
		if space && len(dst) > 0 {
			dst = append(dst, ' ')
		}
		space = false
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst = append(dst, c)
	}
	return dst
}

// headerMatcher checks subjects for a header after normalising both (not safe for
// concurrent use: one per goroutine).
type headerMatcher struct {
	needle    []byte
	rawNeedle []byte // Unicode-aware fallback for headers that normalize to nothing
	buf       []byte
}

func newHeaderMatcher(header string) *headerMatcher {
	return &headerMatcher{
		needle:    NormalizeHeader([]byte(header), nil),
		rawNeedle: bytes.ToLower([]byte(header)),
	}
}

func (m *headerMatcher) match(subject []byte) bool {
	if len(m.needle) == 0 {
		// A header consisting only of non-ASCII characters normalizes to the empty
		// string, which would otherwise match every subject. Keep the original
		// Unicode-aware case-insensitive behavior for that edge case.
		return bytes.Contains(bytes.ToLower(subject), m.rawNeedle)
	}
	m.buf = NormalizeHeader(subject, m.buf)
	return bytes.Contains(m.buf, m.needle)
}
