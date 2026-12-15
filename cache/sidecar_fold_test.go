//go:build darwin || linux

package cache

import (
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func TestOverlongASCIILeafRejectsUnicodeContractions(t *testing.T) {
	fold := cases.Fold()
	for r := rune(utf8.RuneSelf); r <= utf8.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		s := norm.NFD.String(fold.String(norm.NFD.String(string(r))))
		if len(s) > 1 && len(s) == utf8.RuneCountInString(s) && unshortenableASCII(s) {
			t.Fatalf("fold of %U can shorten %q", r, s)
		}
	}
	if !unshortenableASCII(strings.Repeat("x", 255) + "-wal") {
		t.Fatal("an ordinary full-length ASCII entry must remain eligible")
	}
}
