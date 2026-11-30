package booking

import (
	"crypto/rand"
	"strings"
)

// Codes are read aloud at the gate, so the alphabet leaves out characters people
// confuse: 0 and o, 1 and l and i. That gives 31^6, about 888 million. By the
// birthday bound a collision is likely after some 35,000 bookings, which is why
// inserting one can be retried.
const (
	codeAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	codeLength   = 6
)

func newCode() string {
	// Bytes past the last whole multiple of 31 are thrown away. Wrapping them
	// round would make the first few letters more likely than the rest.
	const limit = 256 - 256%len(codeAlphabet)

	code := make([]byte, 0, codeLength)
	var random [16]byte
	for {
		_, _ = rand.Read(random[:]) // Never fails, as documented.
		for _, b := range random {
			if int(b) >= limit {
				continue
			}
			code = append(code, codeAlphabet[int(b)%len(codeAlphabet)])
			if len(code) == codeLength {
				return string(code)
			}
		}
	}
}

// ParseCode normalises what an operator typed or scanned. It checks only the
// shape: whether the code exists is for the lookup to say.
func ParseCode(raw string) (code string, valid bool) {
	code = strings.ToLower(strings.TrimSpace(raw))
	if len(code) != codeLength {
		return code, false
	}
	for _, c := range []byte(code) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return code, false
		}
	}
	return code, true
}
