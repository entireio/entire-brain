package cli

import (
	"strings"
	"testing"
	"unsafe"
)

func TestExpandCJKBigramsReusesPlainString(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"checkpoint", "café", "русский", "literal\uFFFD"} {
		token := strings.Clone(value)
		pieces := expandCJKBigrams(token)
		if len(pieces) != 1 || pieces[0] != token {
			t.Fatalf("expandCJKBigrams(%q) = %q, want [%q]", token, pieces, token)
		}
		if unsafe.StringData(pieces[0]) != unsafe.StringData(token) {
			t.Fatalf("expandCJKBigrams copied the bytes for %q", token)
		}
	}
}
