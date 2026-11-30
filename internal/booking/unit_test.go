package booking

import (
	"strings"
	"testing"
)

func TestPriceRoundsTaxToWholePaise(t *testing.T) {
	for subtotal, want := range map[int]int{20000: 21000, 1: 1, 9: 9, 10: 11, 30: 32, 99999: 104999} {
		if got := price(subtotal); got != want {
			t.Errorf("price(%d) = %d, want %d", subtotal, got, want)
		}
	}
}

func TestNewCodeUsesTheWholeAlphabetEvenly(t *testing.T) {
	const codes = 31_000
	seen := map[rune]int{}
	for range codes {
		code := newCode()
		if len(code) != codeLength || strings.Trim(code, codeAlphabet) != "" {
			t.Fatalf("bad code %q", code)
		}
		for _, c := range code {
			seen[c]++
		}
	}
	// 6,000 expected for each. Five standard deviations is about 380.
	for _, c := range codeAlphabet {
		if n := seen[c]; n < 5600 || n > 6400 {
			t.Errorf("%c appeared %d times, expected about 6000", c, n)
		}
	}
}

func TestOwnershipComparesWholeIDs(t *testing.T) {
	if ownedBy(ownerOf(11, "x"), 1) || !ownedBy(ownerOf(1, "x"), 1) {
		t.Error("user 1 must not own user 11's hold")
	}
}

func FuzzParseCode(f *testing.F) {
	for _, seed := range []string{"abc234", " ABC234 ", "abc-23", "", "ａｂｃ234", "abc23\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		code, valid := ParseCode(raw)
		if !valid {
			return
		}
		if again, ok := ParseCode(code); !ok || again != code || len(code) != codeLength {
			t.Errorf("ParseCode(%q) = %q is not stable", raw, code)
		}
	})
}
